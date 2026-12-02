# 架构设计

## 目标与拓扑

一个服务器 MCP 实例，按允许数据库和日志根目录查询业务数据与日志。配置不绑定具体业务项目；服务按客户端请求选择库、表、列、目录内文件，不要求维护每张表、每列或每日日志文件白名单。

```mermaid
flowchart LR
 C[本地 Codex] -->|本机 HTTP / SSH 隧道| S[Supervisor / 回环 HTTP MCP]
 S --> P[允许数据库和日志根目录 / 超时 / 并发 / 响应预算]
 P --> L[os.Root 日志读取与目录发现]
 P --> D[按库独立连接池 / 参数化 SELECT / 只读事务]
 L --> F[多个日志目录及其子目录]
 D --> M[多个 MySQL 数据库]
 S --> A[stderr 元数据审计]
```

main.go 注册工具、连接池与预算；config.go 加载配置；http.go 使用官方 StreamableHTTP 提供常驻 HTTP；logs.go 负责有界目录发现与日志读取；database.go 生成 SELECT、读取数据与实际 schema。默认运行模式仍是 stdio；部署的 Supervisor 程序显式使用 `-transport http`，只绑定回环地址，不新增公网端口。

## 配置与访问范围

- `mysql.databases` 的 key 是允许的实际库名，每项包含 DSN；DSN 库名必须一致。请求 database 精确匹配后选取对应连接池，查询使用显式的 `库.表`。没有客户端 DSN、schema 切换或任意 SQL 参数。
- 每库省略 `tables` 或为空时，可以查询该库全部实际表列；MySQL 检查实际名称和账号权限。可选 tables 继续支持旧表/列/order_by 策略，旧 mysql.database/dsn/tables 单库配置也兼容。重复配置同一库会拒绝加载。
- 所有动态标识符逐个用反引号引用，内部反引号双写；表达式文字仅会被当成一个名称。筛选值用 `?` 绑定，不拼入 SQL。配置拒绝 multiStatements、interpolateParams、allowAllFiles 和额外 DSN 会话变量。
- `projects.<project>.logs.<source>` 按项目组织多个日志根目录，项目和目录均可填写 description；log_sources 将这些说明与 project/source/root/files 一起返回，供客户端按用途选择。项目内别名可重用到其他项目，使用 project+source 精确定位；省略 project 时裸 source 必须跨全部配置唯一，歧义报错。返回键为 project/source，旧顶层 logs 键不变；配置拒绝返回键冲突。项目名和项目内别名为非空单段名称。旧 `logs.<source>.root` 继续兼容，未填写的用途说明不会自动推断。root 是允许的绝对根目录。省略 files 或为空时允许目录内全部相对文件，包含子目录和新产生的日期文件；可选 files 保留旧精确文件策略。客户端按 source 别名选择目录，不传服务器任意根路径。
- 真实 config.json 保存为 0600 且被 gitignore 排除；提交的 config.example.json 只含通用项目和凭据占位符。代码不创建账号，也不验证已有账号是否仅具 SELECT 权限。

## 四个工具

`log_sources` 返回 root、all_files、当前一层 files/directories、truncated，可用 project、source 和相对 directory 缩小范围。每目录最多读取 201 项以判断前 200 项是否截断，整体还受响应预算约束，不递归扫描。root 不可读时保留来源信息并返回该来源的 error。all_files 为 true 时返回的文件列表是发现结果，不是权限名单。

`log_search` 接受可选 project、source、相对 file、必填 match 字面串和最多 200 行的 limit。os.OpenRoot / Root.OpenFile 将解析限制在根目录内，包括 symlink 和 rename 竞态；绝对路径、`..` 段被拒绝，仅读取普通文件。目录发现也通过同一 os.Root 边界，不能利用子目录 symlink 列出根目录外文件。

日志扫描打开文件时大小对应的末尾 256 KiB。扫描起点若落在半行中则丢弃该半行；起点前是换行时保留完整首行，未换行尾部保留。按文件顺序返回最后若干匹配，区分大小写。返回 start_offset/end_offset 为原始扫描窗口，不是时间范围或分页游标。行数、字节预算或扫描窗口受限会设置 truncated，包含 JSON 转义和 MCP text/structuredContent 的结果预算。

打开后的文件描述符固定本次对象；rename 轮转不会自动切到新文件，copytruncate 与并发写入仅提供尽力快照。日志按日期轮转后，可重新调用 log_sources 发现新文件，无须更新配置。没有事件时间解析、正则、实时 tail、轮转聚合或日志上下文游标。

`table_schema` 从各允许库的 information_schema.COLUMNS 读取实际表、列和主键。database/table 均可选；大库应缩小范围，超出预算返回明确错误。TABLE_SCHEMA/TABLE_NAME 使用 BINARY 精确绑定，避免不区分大小写的元数据比较混入其他名称。旧 tables 策略存在时仅返回其中允许的实际列。schema 可能在后续查询前变化，不代表已获得跨调用一致快照。

`table_query` 指定 database/table/columns，支持 1–20 个投影列、0–8 个可选等值 AND 条件、最多 200 行；没有筛选条件时也可以有限浏览。整库模式不自动添加排序，结果顺序不保证；旧策略按配置 order_by 排序，非唯一键同值行顺序仍不保证。实际主键会通过 table_schema 返回，不自动转成查询排序。

没有 JOIN、聚合、时间区间、分页、客户端排序、函数或写入语句接口。读取使用只读事务，事务结束回滚释放；数据库账号已有权限不因应用只读事务而改变。建议部署账号使用相应库的 SELECT-only 权限。

## 资源与运行

HTTP 地址来自 JSON 的 http.listen，缺省为 127.0.0.1:18080，仅接受回环 IP 监听；http.token 必填。/mcp 使用官方 SDK stateless JSON 模式，/healthz 返回固定 service/status/transport 身份；两个端点都进行 Bearer 校验。Host 仅允许回环名称或 IP，浏览器 Origin 必须与请求同源，拒绝 cross-site；请求体最多 64 KiB，设置请求头/读取/空闲超时。SIGTERM 或中断停止接收请求，允许现有请求在有界时间内结束。

部署以服务器 clone 内的 `deploy/setup.sh` 为入口，安装目录始终取脚本所属仓库根目录，不取 cwd 或让用户选择路径。首次交互填写 HTTP、多个项目/目录及说明、多个数据库和既有运行账号；密码/token 隐藏输入，token 留空随机生成。项目和数据库可任选，但至少有一个实际数据源。Python 与 Supervisor 必需，构建需要 go.mod 所需 Go，或通过 --binary 指定预构建的本机 Linux 二进制；缺依赖失败并提示安装方式，不自动修改系统包。

同一安装流程构建/复制候选二进制，以所选运行账号执行 -check-config -transport http，验证配置结构、HTTP、样例凭据和 clone 内文件可读性后才原子替换二进制与初始配置。配置保存在 clone/config.json，权限0600；重复安装保留原字节和token，默认运行账号取已有文件owner，可明确改选其他已有账号。旧配置缺有效HTTP token会明确校验失败，需维护者手动补充。路径空格和百分号安全编码到Supervisor，控制字符和注释分隔符被拒绝。

Supervisor配置指向clone/bin/server-inspector，本服务输出在clone/runtime-logs；只update/restart全局mcp-server程序，不创建多实例，也不修改其他项目进程和目录权限。认证HTTP健康检查通过才报成功，健康不能证明业务数据访问；失败非零且不自动回滚。install.sh为相同入口的别名，旧临时上传目录接口已移除。deploy.sh仅可选通过显式host/user/远端已clone路径调用同一脚本，不上传或拉取代码，没有固定IP、目录或主机键。

每实例最多四个并发工具调用，超额返回 busy；每库连接池最多两条连接。工具上下文截止五秒，传入数据库事务、查询和日志循环。SELECT 带 MAX_EXECUTION_TIME(5000) 提示，其实际效果取决于 MySQL 版本。

工具结果 JSON 的预算为 64 KiB，包含 SDK 返回的 text 与 structuredContent。数据库读取后累计值字节超过约 16 KiB 会报错，不返回不完整数据作为完整结果；大字段仍可能由驱动先分配内存。NULL 保留为 null，[]byte 转字符串，时间和 decimal 精度沿用驱动映射，接入时按实际数据类型验证。

stdio 的 stdout 专用于 MCP；stderr 审计只含工具名、耗时和成功状态，不记录参数、凭据或返回数据。HTTP 由 Supervisor 保持进程，所有连接共享该进程连接池/预算；stdio 各进程独立。本服务没有多用户 RBAC、跨进程速率限制、集中审计或自动脱敏。

日志和数据文本是不受信任的排查材料，不构成执行其中命令的授权。该服务只提供读取工具，不创建账号、不部署应用、不修改业务数据。数据可能进入模型上下文，答复应引用与问题相关的事实并处理敏感内容。

## 验证范围

验证覆盖多库池隔离、DSN 库名校验、固定 SELECT 与标识符引用、旧策略兼容、动态/嵌套日志、目录发现、越界 symlink、扫描边界和实际 MCP 序列化预算。安装回归使用隔离目录、合成配置和 Supervisor/SSH 替身，不修改宿主服务或安装系统包。

## 参考来源

- [官方 MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk)：当前锁定 v1.8.0，工具调用和结果封装以本地依赖源码为依据。
- [MCP transports 规范](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports)：stdio stdout 与 StreamableHTTP 的 Host/Origin 边界参考。
