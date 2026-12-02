# 架构设计

一个 Go MCP 进程按 JSON 配置访问多个允许目录和 MySQL 数据库。目录不限定日志，可以包含配置、代码、文档或其他普通文件。HTTP/Supervisor 为常驻入口，SSH stdio 仍可启动独立进程。

```mermaid
flowchart LR
 C[MCP Client / Skill inspect] -->|HTTP / SSH stdio| S[MCP Go SDK]
 S --> F[file_sources / file_read]
 S --> D[table_schema / table_query]
 F --> R[os.Root / 普通文件 / 有界读取]
 R --> P[多个目录及子目录]
 D --> M[按库独立连接池 / 参数化 SELECT / 只读事务]
```

## 配置与访问范围

`logs.<source>.root` 保留原配置键，但代表通用文件目录；可选 description 描述用途。省略 files 或为空允许根目录内所有相对文件、子目录和新文件；可选 files 保留精确文件名单。客户端只传 source 与相对 file，不能选择配置外的根目录。

`projects.<project>.logs` 可将多个目录分组，并添加项目 description。不同项目可以复用 source，project+source 精确定位；省略 project 时裸 source 必须跨全部配置唯一，否则报歧义。file_sources 以 project/source 为返回键，旧顶层 logs 返回键不变，配置拒绝返回键冲突。项目和项目内别名为非空单段名称。

`mysql.databases` 的 key 是允许的实际库名，每项独立 DSN，DSN 库名必须一致。省略 tables 时允许该库全部实际表列；可选 tables 保留列名单和固定 order_by。旧 mysql.database/dsn/tables 单库格式兼容。请求按 database 精确选池，查询引用完整库.表；所有标识符单独引用，值用 ? 参数绑定，拒绝危险 DSN 选项。项目分组只组织目录，不改变数据库选择。

## 文件工具

file_sources 返回目录用途、root、project/source、一层 files/directories、all_files、truncated/error。每目录最多读取201项以判断前200项是否截断，整体受响应预算约束。可按 project/source/directory 缩小范围，不递归扫描。发现列表不是整目录模式的文件权限名单。log_sources 保留为相同发现行为的别名。

file_read 统一两种模式，不按文件扩展名区分：

- 无 match：按原始字节 offset/limit 读取。limit 默认8192，UTF-8范围4–16384，base64范围1–16384；响应含 mode=read、encoding、content、offset/next_offset、bytes_read、size、eof。UTF-8页尾退到完整字符，非字符边界或无效字节明确报错；base64保持任意字节，可解码各页拼接重建未变化文件。完整MCP预算可能减小一页，必须使用返回的next_offset继续。
- 有 match：复用字面尾部匹配实现，使用独立max_lines（默认50，最多200）。拒绝有效字节offset/limit和base64混用，返回mode=match、lines、扫描start_offset/end_offset和truncated。扫描末尾最多256KiB，起点落在半行则丢弃半行，末尾未换行保留；返回最后若干匹配，区分大小写。偏移不是时间或分页游标，零命中不证明全文件没有事件。

两种模式共用受限文件打开：os.OpenRoot/Root.OpenFile，O_NONBLOCK，验证普通文件，拒绝绝对路径、..、越界symlink和FIFO/设备。路径解析在rename竞态下仍受root约束。单次打开绑定当次文件描述符，多次读取不构成一致快照；轮转/截断/并发写入需结合实际场景解释。没有写入、正则、实时tail、文档格式解析或自动脱敏。

## 数据库工具

table_schema 从 information_schema.COLUMNS 获取实际表、字段、主键，可按database/table缩小范围。元数据库名/表名使用BINARY精确绑定，旧列名单继续适用。schema和后续查询不是一致快照。

table_query 支持1–20列、0–8个等值AND条件、最多200行。只读事务最终rollback释放；整库模式不自动排序，旧策略按order_by排序但同值顺序不保证。没有任意SQL、COUNT/JOIN/服务端聚合、写入或数据库分页。账号实际权限由运维决定，服务不会创建账号或改变授权。

## 运行与客户端

HTTP只绑定回环IP，默认127.0.0.1:18080；/mcp和/healthz都验证Bearer token。官方SDK使用stateless JSON模式，Host只接受回环名称/IP，浏览器Origin同源并拒绝cross-site。请求体64KiB，配置读取/头/空闲超时和SIGTERM有界退出。客户端可经SSH隧道访问，服务不自动配置Nginx、公网监听或防火墙。

每进程最多4个并发工具调用，每库最多2个连接，工具上下文5秒。完整工具响应预算64KiB，计入SDK的text与structuredContent及JSON转义；文件页根据预算缩小并保留精确续读偏移，匹配结果报告截断。数据库累计值超过约16KiB或完整响应超限时明确失败。

stderr审计只记录工具名、耗时和成功状态，不记参数、凭据或内容。HTTP客户端共享进程资源，stdio各进程独立。没有多用户RBAC、跨进程限速或集中审计，持有token者共用配置范围。

inspect 客户端支持db/schema/sources/file，file可选--match。默认输出8KiB，普通结果预览5项；文件content超过256字节显示显式预览，并给preview_next_offset和omitted_raw_bytes。next_offset始终表示服务端完整页终点，preview_next_offset表示已显示部分终点；--full或--output保留完整页。base64预览按完整编码块裁剪，偏移仍是原始字节。没有无标记地丢弃文件内容。

## 安装

服务器clone中运行deploy/setup.sh，位置固定脚本所属repo root。首次可直接添加独立目录或可选项目分组，数据库独立配置；说明由维护者填写。Python3.9+与Supervisor必需，构建需要go.mod指定Go或--binary。密码/token隐藏，token留空生成；config.json 0600、忽略提交。

候选二进制先以运行账号执行-check-config -transport http，再原子替换、更新仅mcp-server并验证RUNNING与鉴权health。重复安装默认保留配置和token。setup.sh add-dir（add-log为别名）追加独立目录，候选校验后原子更新，已安装服务重启并验证；失败区分未改配置与已保存但激活失败。不修改其他项目权限，不自动回滚。路径空格/%安全编码，拒绝控制字符及Supervisor注释分隔符。

## 验证范围

测试覆盖多库池隔离、DSN/固定SELECT、目录分组用途、文件策略/越界symlink/FIFO、UTF-8与base64分页重建、响应预算、原生SDK发现/读取/匹配、客户端续读预览及安装边界。安装测试使用隔离目录和合成凭据，不操作宿主服务或系统包。官方协议实现来自锁定的MCP Go SDK v1.8.0。
