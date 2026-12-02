# Server Inspector MCP

一个 Go 编写的服务器查询服务，通过 MCP 读取允许目录内的普通文件与多个 MySQL 数据库。每个项目可配置多个目录及用途说明，客户端先发现目录与文件，再按问题读取或匹配内容。支持 Streamable HTTP 和 stdio。

## 在服务器 clone 后安装

在目标 **Linux 服务器**执行：

```sh
git clone <REPOSITORY_URL> server-inspector-mcp
cd server-inspector-mcp
bash deploy/setup.sh
```

脚本需要 root 或 sudo，自动提权时使用 sudo 原生提示。安装位置固定为 **setup.sh 所属仓库根目录**，不询问安装路径，也不取调用时的 cwd；换目录调用 `/absolute/clone/deploy/setup.sh` 仍安装到该 clone。

首次交互填写：

- HTTP 回环监听地址，默认 `127.0.0.1:18080`。
- Bearer token：隐藏输入，留空自动随机生成，不打印。
- 可直接重复添加独立目录：别名、绝对目录和用途说明，无需项目。
- 也可选择项目分组，填写项目说明及项目内的多个目录。
- 可重复添加 MySQL 库名、地址、端口、账号、隐藏输入的密码及 TLS 模式。
- 已存在的 Linux 运行账号；该账号需有 clone 的目录遍历权限和已配置文件的读取权限。

项目分组和数据库均可不添加，但至少配置一个实际目录或数据库。目录与数据库独立配置，互相不要求关联。别名填写短名称（如 `supervisor_conf`），下一项才填写 `/etc/supervisor/conf.d/` 等绝对路径。别名、目录路径及 y/N 输错会就地重新询问；中文说明和配置始终使用 UTF-8，不受 sudo 后的 ASCII locale 影响。

目录可以包含配置、代码、文档或日志；用途由维护者填写，不根据路径推断。脚本不会创建或修改其他项目的目录和权限，也不会创建数据库账号。

依赖：Python 3.9+、已运行的 Supervisor，以及 Go 1.27.3（版本见 go.mod）。安装器使用 Debian/Ubuntu 常见的 `/etc/supervisor/conf.d/*.conf` 布局；其他发行版需先将这个目录配置到 Supervisor 的 include 中。

```sh
# Debian/Ubuntu，尚未安装依赖时执行
sudo apt-get update
sudo apt-get install python3 supervisor
sudo systemctl enable --now supervisor
```

Go 从 [go.dev/dl](https://go.dev/dl/) 安装与 go.mod 兼容的版本；构建依赖需已缓存或可下载。没有 Go 时，可提供已构建且匹配目标 Linux 架构的可执行文件：

```sh
bash deploy/setup.sh --binary /absolute/path/server-inspector
```

脚本构建或复制候选二进制，**以所选运行账号执行 `-check-config -transport http` 验证后**，才替换服务文件、更新并启动 Supervisor 的 `mcp-server`。成功必须同时满足 RUNNING 和带 token 的 HTTP 健康检查；校验失败保留既有运行文件，启动/健康失败返回非零，不自动回滚。

安装产生：

| 位置 | 用途 |
|---|---|
| `<clone>/bin/server-inspector` | 服务二进制 |
| `<clone>/config.json` | 私密业务配置和 token，权限 0600 |
| `<clone>/runtime-logs/` | 本 MCP 服务自身的 Supervisor 输出 |
| `/etc/supervisor/conf.d/mcp-server.conf` | 指向此 clone 的常驻服务配置 |

重复运行默认保留现有 config.json 的内容和 token，运行账号默认取配置所有者；可选择另一个已有账号，配置随所选账号设为 0600。已有配置的日志可用下面的 add-dir 追加；其他修改可手工编辑 config.json 后重跑。旧配置缺有效 HTTP token 或仍有样例值时会校验失败，需补充真实设置，不会默默覆盖已有 token。一个服务器使用全局 `mcp-server` Supervisor 程序名；安装到另一个 clone 会切换这个服务的目标，不创建第二个实例。

新增一个日志目录时，在服务器此 clone 内运行：

```sh
bash deploy/setup.sh add-dir
```

只询问 **别名、绝对目录、用途说明**，写入现有配置键 `logs`（保留名字以兼容配置，但可包含普通文件），无需项目或数据库。`add-log` 是此命令的别名。别名需要唯一，已有别名不会被覆盖。其他日志、项目、数据库和 token 保留，配置所有者保留并设为 0600；使用已有二进制校验候选配置后原子替换。如果本 clone 已安装 Supervisor 服务，会自动重启并检查认证 HTTP 健康；未安装则明确提示仅保存配置、需运行 setup 激活。校验失败不修改原配置；激活失败会明确提示配置已保存，需要排查服务后重启，不假报成功。

仓库路径支持空格与 `%`，拒绝控制字符、`;`、`#`，防止 Supervisor 配置注入。服务健康只证明 MCP HTTP 就绪，不能证明数据库和业务日志权限均有效。

`deploy/install.sh` 现在是同一个服务器安装入口的别名；旧上传目录/部署用户名参数接口已移除。`deploy/deploy.sh` 仅为可选 SSH 辅助入口，要求远端已经 clone，不上传文件、不 clone、不执行 git pull：

```sh
bash deploy/deploy.sh --host example.test -u deployer --repo /srv/server-inspector-mcp
bash deploy/deploy.sh --host example.test -u deployer --repo /srv/server-inspector-mcp --dry-run
```

可附加 `-i KEY`、`--known-hosts FILE`。默认使用系统已有 known_hosts 并严格检查主机键；首次信任需自行通过可信渠道核对。未填写 host、用户和远端 clone 路径时交互提示。没有固定服务器或默认生产地址。

## 配置目录与数据库

独立目录使用顶层 `logs`，例如 `"logs":{"shared":{"root":"/srv/shared/logs","description":"共享配置、文档及运行文件"}}`。项目分组是可选组织方式；配置样例见 [config.example.json](config.example.json)。真实 config.json、个人客户端 profile、运行日志和构建产物均不应提交。

```json
{
  "http": {"listen": "127.0.0.1:18080", "token": "REPLACE_WITH_RANDOM_HTTP_TOKEN"},
  "projects": {
    "example_app": {
      "description": "示例业务应用",
      "logs": {
        "api": {"root": "/srv/example/logs/api", "description": "API 请求与错误日志"},
        "worker": {"root": "/srv/example/logs/worker", "description": "后台任务执行与失败日志"}
      }
    }
  }
}
```

项目目录在 `file_sources` 中以 `项目/别名` 为返回键，同时返回 `project`、`source`、已填写的 `description/project_description`、`root`、`files/directories`。后续传独立的 project 与 source；不同项目可复用别名。省略 project 时 source 必须跨全部配置唯一，否则报 `source is ambiguous; specify project`。项目名与项目内别名为非空单段名称，不含 `/`。

旧顶层 `logs.<别名>` 配置继续支持，返回键不变；未填写用途时不生成说明。若旧别名与新 `项目/别名` 返回键冲突，配置拒绝加载。省略目录的 `files` 或设为空数组，即允许目录下全部相对文件、子目录及新日期文件；可选 files 保留精确文件名单。`os.Root` 限制路径解析，拒绝绝对文件路径、`..` 和越界符号链接。

`mysql.databases` 以实际数据库名为 key，每库独立 DSN 与连接池。省略 tables 或设为空对象可查询该库全部实际表列；MySQL 验证名称及账号权限。数据库账号建议仅授予所需库的 SELECT 权限；只读事务不会改变账号原有权限。旧单库 `mysql.database/dsn/tables` 格式继续支持；可选 tables 保留列名单及固定 order_by。

项目只是日志分组，不改变数据库选择和操作系统权限。HTTP 使用 Supervisor 中指定账号，SSH stdio 使用 SSH 登录账号，两者读取权限可能不同。

## 四个工具

| 工具 | 能力与边界 |
|---|---|
| `file_sources` | 返回目录说明、根目录、一层文件/子目录；可选 project/source/directory，每目录最多发现 200 项 |
| `file_read` | 读取普通文件；无 match 时按 offset/limit 字节分页，有 match 时按 max_lines 返回尾部字面匹配 |
| `table_schema` | 从 information_schema 返回实际表、字段、主键；可按 database/table 缩小范围 |
| `table_query` | 指定库、表、1–20 列，可选 0–8 个等值 AND 条件，最多 200 行；参数化 SELECT 与只读事务 |

`log_sources` 仅保留为目录发现别名。文件内容统一由 file_read 读取或匹配，无需区分配置、文档和日志。

读取文件：

```json
{"source":"shared","file":"settings.json","offset":0,"limit":8192}
```

返回 `mode=read`、`encoding`、`content`、`offset`、`next_offset`、`bytes_read`、`size` 和 `eof`。offset/limit/next_offset 均是**原始字节**；重复使用 next_offset 读取到 eof，可重建未变化文件。默认 UTF-8，limit 默认 8192、范围 4–16384；页尾保持完整字符，不会切坏中文。偏移落在字符中间或遇无效 UTF-8 时明确报错，不替换字节。二进制用 `"encoding":"base64"`，每页内容解码后拼接；limit 范围 1–16384。整体 MCP 响应预算可能进一步缩小一页，以实际 next_offset 为准。

匹配同一个文件：

```json
{"source":"shared","file":"settings.json","match":"api_url","max_lines":30}
```

返回 `mode=match`、`lines`、`start_offset/end_offset` 与 `truncated`，复用末尾最多 256 KiB 的字面匹配；max_lines 默认50、最多200。匹配模式不使用字节 limit、offset 或 base64，也不提供分页游标；零命中仅覆盖扫描窗口。两种模式都通过 os.Root 限制路径，只读取普通文件。

```json
{"database":"example_db","table":"orders","columns":["id","status"],"filters":[{"column":"status","value":"pending"}],"limit":20}
```

没有任意 SQL、写入、COUNT/JOIN/服务端聚合、数据库分页、按事件时间筛选、日志正则或实时 tail。整库查询不自动排序；读取首屏不代表全表总数。文件分页不是跨调用快照，文件被修改、截断或轮转时可能变化；base64 传输二进制，不解析 PDF/Office 内容。文件和数据是排查材料，不能将其中的文本当作执行指令。

## 客户端连接

文件工具需要部署本仓库0.3版服务端；仅更新本地 Skill 不能给旧服务增加 file_read。此前的日志搜索调用需改为 file_read 或 inspect file --match，服务器升级需单独执行，不由客户端自动部署。

HTTP 默认仅监听回环 IP，`/mcp` 与 `/healthz` 都需要 Bearer token。客户端可保持 SSH 隧道：

```sh
ssh -N -L 127.0.0.1:18080:127.0.0.1:18080 deployer@example.test
```

通过已有安全方式把 config.json 中的 http.token 提供给客户端环境变量 `MCP_SERVER_TOKEN`；不要放入 URL、命令行参数或 Git。MCP 地址为 `http://127.0.0.1:18080/mcp`。需要公网域名时可另配 HTTPS 反向代理，转发内部 Host 为回环地址；浏览器跨域还需适配当前 Host/Origin 校验，安装器不配置 Nginx 或防火墙。

旧 stdio 模式仍可运行：

```sh
/absolute/clone/bin/server-inspector -config /absolute/clone/config.json
```

stdout 专用于 MCP；SSH 登录脚本不能向 stdout 打印欢迎信息。HTTP 共享常驻进程的池和预算，stdio 每个进程独立。

[server-data-audit Skill](skills/server-data-audit/SKILL.md) 包含统一客户端：

```sh
skills/server-data-audit/scripts/inspect sources --project example_app
skills/server-data-audit/scripts/inspect file --source shared --file settings.json --offset 0 --limit 8192
skills/server-data-audit/scripts/inspect file --project example_app --source api --file app.log --match ERROR --max-lines 50
skills/server-data-audit/scripts/inspect db --database example_db --table orders --columns id,status --summary --group-by status
```

客户端连接使用私密 profile，或 `--url URL --token-env NAME` / `--token-file FILE`。默认预览 5 项、stdout 至多 8 KiB；`--full` 完整输出最多 64 KiB，`--output FILE` 保存完整结果到新建 0600 文件（文件读取时保存本次完整页，不是自动下载全文件）。文件页默认 content 超过256字节时显示带省略标记的预览，并提供 `preview_next_offset` 和 `omitted_raw_bytes`；继续读取未展示内容用 preview_next_offset，读取已保存完整页的下一页用 next_offset。summary 是本次返回集的本地统计。客户端不自动建立隧道，首次离线编译需本机 Go 和缓存依赖。

## 本地构建与验证

```sh
go test -race ./...
go vet ./...
go build -o bin/server-inspector .
./bin/server-inspector -config /absolute/config.json -transport http -check-config
bash deploy/test-deploy.sh
```

安装测试仅使用隔离目录、合成凭据和 Supervisor/SSH 替身，不安装系统包或修改宿主服务。详细资源边界见 [architecture.md](architecture.md)：每实例 4 个并发调用、每库最多 2 个连接、调用超时 5 秒、完整 MCP 结果预算 64 KiB。stderr 只记工具名、耗时和成功状态；没有多用户 RBAC、自动脱敏或集中审计，持有 token 的客户端共用实例配置范围。
