## ipaas-agent 使用指南

这份文档是"怎么把它跑起来并确认它在工作"的完整说明。所有行为描述都对应仓库里的实际代码
（含函数名与文件位置），字段与错误码的权威说明见 [README](../README.MD)，本文补充部署、
排错与长期运行部分。

- 适用版本：v1.0.0 及之后的 main 分支
- 运行形态：单个 Go 可执行文件，无命令行参数，无图形界面
- 支持平台：linux/amd64、linux/arm64、windows/amd64、darwin/amd64、darwin/arm64

---

## 1. 它是什么，解决什么问题

`ipaas-agent`（产品名"本地网关"）是装在**你自己的内网里**的一个常驻进程。它主动向外
发起一条到钉钉开放平台的 WebSocket 长连接，钉钉的连接平台（iPaaS）需要访问你内网的
HTTP 接口或数据库时，把请求顺着这条已有的连接送进来，由网关在本地执行后原路返回。

因此：

- 你的内网**不需要对公网开放任何端口**，只需要能出网访问 `https://api.dingtalk.com`。
- 数据库的账号密码、内网地址**只留在本地配置文件里**，不随请求发到平台。
- 网关本身不做鉴权、不做缓存、不做格式转换，它是一个"执行器"：收到什么动作就在本地执行什么。

数据流概括：

```text
连接平台的动作 ──(钉钉云端)──> 长连接 ──> 本地网关 ──> 内网 HTTP / MySQL / PG / SQL Server / Oracle
                                  <───────── 执行结果 ─────────┘
```

两条默认的安全边界，部署前请先知道：

- **HTTP 动作默认只允许访问私网地址**，回环与公网目标默认拒绝，需要放行的目标写
  `plugins.http.allow_targets`（见 4.7）。
- 注册长连接时会上报三项终端信息：主机名、操作系统版本、网关版本
  （`pkg/client/client.go` 的 `WithExtras`，取自 `pkg/sysinfo` 与 `pkg/buildinfo`）。
  它们会显示在连接平台控制台的"活跃终端"里。数据库连接信息与 SQL 结果不在上报范围内。

---

## 2. 开始之前需要准备的东西

1. **一个钉钉开放平台应用**，拿到 `Client ID`（AppKey）和 `Client Secret`（AppSecret）。
   在[钉钉开发者后台](https://open-dev.dingtalk.com/#/)创建，应用需要开通 Stream 模式
   相关的连接能力。
2. **一台能常驻运行的机器**（Linux/Windows/macOS 都行），要求：
   - 能出网访问 `api.dingtalk.com:443`；
   - 能连通你要代理的那些内网地址和端口；
   - 一个可写目录（网关会在运行目录里读配置、写日志）。
3. **连接平台侧的一个连接器/动作**，用来触发到网关的调用。这部分在钉钉控制台操作，
   入口和字段名以控制台为准，本文档只说明网关这一侧会收到什么、怎么回应。

如果这台机器只能经代理出网，还需要一个可用的 HTTP 或 SOCKS5 代理，见 4.3。

---

## 3. 安装

### 3.1 直接下载发布产物（推荐）

从 [Releases](https://github.com/open-dingtalk/ipaas-agent/releases) 下载对应平台的
可执行文件，放到一个固定目录，例如：

```text
/opt/ipaas-agent/
├── ipaas-agent              # 或 ipaas-agent.exe
└── config.yaml              # 需要你自己创建
```

- 产物命名为 `ipaas-agent-<版本号>-<goos>-<goarch>`，Windows 带 `.exe` 后缀。
  版本号**不带 `v` 前缀**（流水线从 tag 名剥掉前导 `v`），例如 `ipaas-agent-1.0.0-linux-amd64`。
- Release 里的资产是**单个二进制，不是压缩包**，下载后不需要解压；Linux/macOS 记得
  `chmod +x`。从 Actions 的 artifact 下载才是 zip。
- 不产出 windows/arm64。

### 3.2 从源码构建

```bash
git clone https://github.com/open-dingtalk/ipaas-agent.git
cd ipaas-agent
go build -o ipaas-agent .
```

带上版本信息（发布流水线用的就是这条，见 `.github/workflows/action.yml`）：

```bash
go build -ldflags "-X github.com/open-dingtalk/ipaas-agent/pkg/buildinfo.BuildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ) \
  -X github.com/open-dingtalk/ipaas-agent/pkg/buildinfo.GitCommit=$(git rev-parse --short HEAD) \
  -X github.com/open-dingtalk/ipaas-agent/pkg/buildinfo.Version=1.0.0" -o ipaas-agent .
```

注入点是 **`pkg/buildinfo` 包，不是 `main`**（旧文档里的 `-X main.Version` 已失效，
照抄不会报错但版本恒为 `DEV`）。不传 `-ldflags` 时三个值都是 `DEV`：除了启动日志，
`DEV` 还会作为 `extras.version` 上报到控制台，所以手工构建的包在"活跃终端"里显示的
就是 `DEV`。

### 3.3 一个必须知道的坑：一切路径都以"进程工作目录"为准

这是最常见的启动失败原因。代码里：

- 配置查找用的是相对路径 `.` 和 `./config`（`pkg/config/load.go` 的 `LoadConfig`）；
- 日志用的是相对路径 `log1.txt`、`log2.txt`（`pkg/logger/logger.go`）。

两者都相对于**进程的当前工作目录**，不是相对于可执行文件所在目录。也就是说：

```bash
cd /opt/ipaas-agent && ./ipaas-agent      # 正确：能找到 config.yaml
/opt/ipaas-agent/ipaas-agent              # 错误：会在当前目录下找配置
```

第二种写法会报 `读取配置文件出错: Config File "config" Not Found`。用 systemd、任务计划
程序、容器等托管启动时，务必显式设置工作目录（见第 8 节）。

---

## 4. 配置文件

### 4.1 文件名与查找顺序

- 固定叫 `config`，扩展名 `.yaml` 或 `.yml` 都能被加载（建议统一用 `config.yaml`）。
- 查找顺序：先当前工作目录，再 `./config` 子目录。
- **没有命令行参数**，不能用 `-c` 指定配置路径，文件名也不可改。

### 4.2 完整示例

下面是一份覆盖主要能力的配置，实际使用时删掉用不到的部分即可：

```yaml
# ---------- 认证：必填 ----------
auth:
  clientID: dingeypapxxxxxxxxxxx
  clientSecret: xxxxxxxxxx7mQjlIF7q6YiFitxxxxxxxxxxxxxxxxxxxx
  # 以下各项都可省略
  openAPIHost: https://api.dingtalk.com   # 专有云/预发环境才需要改
  proxy: ""                               # 只能经代理出网时填写，仅支持 http:// 与 socks5://
  # 各库的 allow_remote 决定"能否由平台临时下发连接参数"，默认 false，见 4.6
  mysql:
    allow_remote: false
  pgsql:
    allow_remote: false
  mssql:
    allow_remote: false
    # SQL Server 的兼容性参数，原样拼进连接串尾部
    less_common_parameters: "encrypt=disable;trustServerCertificate=true"
  oracledb:
    allow_remote: false

# ---------- 超时：可省略，单位毫秒 ----------
timeout:
  db_ms: 60000             # 一次数据库动作的期限，范围 1000 ~ 3600000，不能关闭
  # 注意：http_default_ms / http_max_ms 从未生效，写了只会在日志里提示可以删除。
  # HTTP 动作的超时由平台随请求下发，本地不可配，见 4.7。

# ---------- HTTP 动作的目标放行规则：可省略 ----------
plugins:
  http:
    # 不写这一段 = 默认只放行私网网段（10/8、172.16/12、192.168/16、fc00::/7）
    # 写了这一段 = 替换默认规则，只有列出的目标可访问，内网网段要一并列出
    allow_targets:
      - 10.0.0.0/8
      - erp.internal
  mysql:
    - host: 127.0.0.1
      port: 3306
      user: root
      password: root
      database: example
      config_key: default
  pgsql:
    - host: 127.0.0.1
      port: 5432
      user: postgres
      password: postgres
      database: example
      config_key: pg-main
  mssql:
    - host: 127.0.0.1
      port: 1433
      user: sa
      password: sa123456A
      database: TestDB
      config_key: sqlServer
  oracledb:
    - host: 127.0.0.1
      port: 1521
      user: system
      password: example
      service_name: FREE    # 与 sid 二选一
      config_key: oracle-main
```

注意 YAML 里顶层键不可重复，`auth` 下的各库开关必须像上面那样写在同一个 `auth:` 块内。
`plugins.http` 与 `plugins.<库名>` 形状不同：前者是对象（只有 `allow_targets`），后者是列表。

### 4.3 `auth` 认证

| 键 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `auth.clientID` | 是 | 无 | 应用的 Client ID / AppKey |
| `auth.clientSecret` | 是 | 无 | 应用的 Client Secret / AppSecret |
| `auth.openAPIHost` | 否 | `https://api.dingtalk.com` | 开放平台地址，专有云或预发环境才需要改 |
| `auth.proxy` | 否 | 空（直连） | 出网代理，如 `http://127.0.0.1:7890`、`socks5://127.0.0.1:1080` |
| `auth.<库名>.allow_remote` | 否 | `false` | 是否允许平台临时下发连接参数，见 4.6 |
| `auth.mssql.less_common_parameters` | 否 | 空 | 追加到 SQL Server 连接串尾部的参数，`k=v;k=v` |

两个兼容写法，读代码时容易困惑，这里说明清楚（`pkg/config/load.go` 的 `GetAuthClientConfig`）：

- `client.client_id` / `client.client_secret` 是旧版字段名，仍然可用；**同名时 `auth.*` 优先**。
- `client.proxy` 同样可用，但优先级低于 `auth.proxy`。

两个环境变量（`pkg/config/load.go` 里显式 `BindEnv`）：

```bash
export IPAAS_AGENT_AUTH_OPEN_API_HOST=https://api.dingtalk.com
export IPAAS_AGENT_AUTH_PROXY=http://127.0.0.1:7890
```

**只支持这两个环境变量**，其它配置项不能通过环境变量注入；环境变量的值优先于文件。

`clientID` 或 `clientSecret` 为空时进程不会立刻报错退出，而是一直建不起连接并在后台重试，
`log1.txt` 里会持续出现连接失败。排查连接问题时先看这两项是否为空。

`auth.proxy` 的完整写法、放行要求与报错口径见 README「代理与重连」，这里只记三条最容易踩的：

- 只接受 `http://` 与 `socks5://`。`https://`、`socks5h://`、`socks4://`、缺协议前缀、
  少 `//`、空主机、端口越界等写法**启动即报错**，不会带着半可用的配置反复重试。
- 代理侧要放行 CONNECT 到 `api.dingtalk.com:443`（或 `auth.openAPIHost` 指定的主机）
  **以及接入点响应里动态返回的 wss 主机**。只放行前者会出现"取接入点成功、握手失败"。
- 它**只作用于"连钉钉"这一个方向**。内网 HTTP 转发与数据库连接都直连内网，既不读
  `auth.proxy` 也不读 `HTTP_PROXY` / `HTTPS_PROXY`。

### 4.4 `plugins.*` 数据源

四个数据源的配置格式一致，都是**列表**，一个 `config_key` 对应一套库。字段定义在
`pkg/plugins/sql_executor.go` 的 `Body` 结构体：

| 字段 | 适用 | 说明 |
| --- | --- | --- |
| `host` | 全部 | 主机名或 IP。MSSQL 另接受 ADO 写法：`tcp:10.0.0.1`、`10.0.0.1,1433`、`10.0.0.1\实例名` |
| `port` | 全部 | **必填，没有默认端口**。整数或字符串都行（`FlexInt` 兼容两种写法）；MSSQL `host` 里自带的端口被它覆盖 |
| `user` | 全部 | 数据库账号。注意是 `user`，不是 `username` |
| `password` | 全部 | 密码 |
| `database` | MySQL / PG / SQL Server | **只能是库名**。夹带 `?parseTime=true`、`?sslmode=disable` 这类参数会被当成库名的一部分（连接失败），不再生效 |
| `service_name` | Oracle | 服务名，与 `sid` 二选一 |
| `sid` | Oracle | SID，与 `service_name` 二选一 |
| `config_key` | 全部 | 这套配置的引用名，平台侧就靠它指定用哪个库 |
| `address` | — | 兼容保留字段，会被解析但**不参与任何连接串**，写不写都不生效 |
| `connection_str` | — | 同上，当前代码未使用 |

各数据库实际生成的连接串（摘自代码）：

```text
MySQL       user:password@tcp(host:port)/database        （驱动 FormatDSN）
PostgreSQL  host=... port=... user=... password=... dbname=... sslmode=disable connect_timeout=<秒>
SQL Server  sqlserver://user:password@host[/instance]?database=...&<less_common_parameters 并入 query>
Oracle      go_ora.BuildUrl(host, port, service_name, user, password, {SID: sid, TIMEOUT: <秒>})
```

由此可得几个实际约束：

- **PostgreSQL 强制 `sslmode=disable`**，不能通过配置开启 TLS。
- SQL Server 的 TLS 相关参数只能通过 `auth.mssql.less_common_parameters` 追加，
  这是兼容只支持 TLS 1.0/1.1 的旧 SQL Server 的唯一入口。键不区分大小写、值两端空格会被
  去掉、同名键后者覆盖前者；写错时云端只收到"数据库连接参数无效"，原始原因在 `log1.txt`。
- Oracle 同时填 `service_name` 和 `sid` 时行为由驱动决定，请只填一个。
- 数据库连接是**每次动作临时建立、用完立刻关闭**（各插件 `DoSQLExecute` 里 `defer db.Close()`），
  没有连接池。所以网络抖动表现为单次失败，不会因为连接池失效而持续报错。
- MySQL 结果里驱动以 `[]byte` 返回的列（文本、日期、`BLOB` 等）统一转成字符串，
  二进制内容需要自行再解码。

### 4.5 密码里的特殊字符

密码含 `#`、`:`、`{`、`&`、`*` 或前导空格时用引号包起来，否则会被 YAML 当成注释或锚点，
表现为"密码明明是对的但一直连不上"：

```yaml
password: "p@ss#word:123"
```

### 4.6 `allow_remote`：谁来决定连哪个库

判断逻辑在四个插件的 `HandleMessage` 里，完全一致：

```go
if remoteConf.ConfigKey == "" && p.AllowRemote {
    // 直接用平台报文里带来的 host/port/user/password/database
} else {
    // 用 config_key 去本地配置里找，找不到就失败
}
```

展开成三条结论：

- 平台**带了** `config_key` → 一定走本地配置，`allow_remote` 此时不起作用。
- 平台**没带** `config_key` 且 `allow_remote: true` → 用平台传来的连接参数。
- 平台**没带** `config_key` 且 `allow_remote: false` → 报 `未找到配置或不允许远程配置`。

四个库都显式 `SetDefault(..., false)`。它本质是一个安全开关：打开意味着允许云端指定一个
任意的内网地址去连，请按需权衡。

### 4.7 HTTP 动作的目标限制与响应上限

实现见 `pkg/plugins/v1/http_policy.go`，完整口径见 README「http 插件」。要点：

- 默认只放行私网：`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`fc00::/7`。
  回环（`127.0.0.1` / `localhost`）、链路本地与公网地址默认拒绝，
  错误码 `LOCAL_AGENT_TARGET_FORBIDDEN`。
- `plugins.http.allow_targets` 是字符串列表，每项为主机名、IP 或 CIDR（不支持通配符、
  端口、URL）。**它替换默认规则而非追加**，要放行内网就把内网网段一并列出。
  列表里有一项写错（如 `10.0.0.256`、带端口）时整个 HTTP 插件停用并在启动界面/日志提示，
  改对后热更新自动恢复。
- 域名解析出多个地址时任一通过即放行，建连只连向通过校验的地址；重定向逐跳重新校验，
  最多 10 跳（`LOCAL_AGENT_REDIRECT_LIMIT`）。
- 云厂商实例元数据 / 凭据端点**始终拒绝，写进白名单也无效**：`169.254.169.254`、
  `169.254.170.2`、`169.254.170.23`、`fd00:ec2::254`、`fd00:ec2::23`、`fd20:ce::254`、
  `100.100.100.200`、`169.254.0.23`、`168.63.129.16`。
- 响应体上限 10 MB，超过返回 `LOCAL_AGENT_RESPONSE_TOO_LARGE`。

### 4.8 `timeout`：超时口径

单位统一为**毫秒**。实现见 `pkg/config/v1/timeout.go` 与 `pkg/plugins/v1/http_policy.go`。

**HTTP 动作：本地配置文件改不了它。**

- 超时由连接平台随每次请求下发，**协议 1.0 与 2.0 都是毫秒**（旧文档写的"1.0 是秒、
  代码会 `*1000`"已不成立，`NormalizeHTTPTimeout` 对两个协议一视同仁）。
- 平台没下发或下发 `0`/负数 → 按 **10 秒**；超过 **55 秒** → 按 55 秒执行。
- `timeout.http_default_ms` / `timeout.http_max_ms` **从未生效**，写了会在启动日志里
  提示可以删除（`pkg/config/load.go`）。

**数据库动作：`timeout.db_ms`**

| 键 | 默认 | 范围 | 说明 |
| --- | --- | --- | --- |
| `timeout.db_ms` | `60000` | `1000` ~ `3600000` | 写 `0` 或省略等于默认值；超出范围按就近边界生效并在日志提示；**不能关闭** |

它能约束到哪些阶段**取决于驱动**，不是"建连 + 握手 + 执行 + 取数"四阶段全覆盖：

| 驱动 | 实际约束 |
| --- | --- |
| MySQL | 建连、执行、取结果都受约束，期限到期即断开连接 |
| MSSQL | 执行与取数受连接级读写期限约束；建连另有驱动自带的 **15 秒**期限，先到先报 |
| Oracle | 驱动按这个值换算出 `TIMEOUT`，给每次网络读写设期限 |
| PGSQL | **只有建连与握手受约束**。pq 握手结束后把连接期限清零，执行与取数没有驱动级期限；到期只是另开连接发取消请求，不关正在读的那条连接 |

由此：

- 超过 60 秒的查询请调大 `db_ms`；PGSQL 取数阶段被中间设备吞包时，调大这个值也不解决问题。
- 本地期限到了返回 `LOCAL_AGENT_DB_TIMEOUT`，整次动作按失败返回，**不会**返回取了一半的结果。
- **驱动自带的更短期限先到时返回驱动原始错误**，不是 `LOCAL_AGENT_DB_TIMEOUT`，
  调大 `db_ms` 对这类失败无效（典型是 MSSQL 建连的 15 秒、`less_common_parameters` 里
  显式写的 `connection timeout`——后者以用户配置为准）。
- PGSQL 握手与 Oracle 网络读写由驱动按"秒"计时，不足 1 秒向上取整。
- 回调上下文被取消（例如长连接断开）返回 `LOCAL_AGENT_DB_CANCELED`。

### 4.9 协议 1.0 的 MySQL 代理：走顶层 `mysql:` 键

历史遗留：协议 1.0 的 MySQL 代理读的是**顶层 `mysql:`**，和 2.0 的 `plugins.mysql` 是两套
互不相通的配置（`pkg/plugins/v1/proxy_mysql.go` 的 `findConfigByKey` 里
`snapshot.UnmarshalKey("mysql", ...)`）。字段名也不同：

```yaml
# 只有需要兼容协议 1.0 的 MySQL 连接器时才需要这一段
mysql:
  - addr: 127.0.0.1:3306      # 注意：addr 是 host:port 合写
    username: root            # 注意：这里是 username，不是 user
    password: root
    database: example
    config_key: legacy-v1
```

如果连接平台上用的是旧版 MySQL 连接器，而配置只写了 `plugins.mysql`，日志里会出现
`mysql config xxx not found`，云端收到明确的失败 `未找到 MySQL 配置: xxx`。
（v1.0.0 之前这里返回的是"成功、结果 `null`"，最容易被误判成网络问题。）

### 4.10 配置热更新

网关监听配置文件变化（`viper.WatchConfig` + 100ms 去抖），保存即生效，不用重启。
生效范围分两类：

- **立即生效**：`plugins.*` 数据源、`plugins.http.allow_targets`、`auth.*.allow_remote`、
  `auth.mssql.less_common_parameters`、`timeout.db_ms`（每次调用现读）。
- **下次重连时生效**：`auth.clientID`、`auth.clientSecret`、`auth.openAPIHost`、`auth.proxy`。
  这几项在建连那一刻读取；重连会重新读配置，所以运行期间改对它们，下一次掉线重连就用新值，
  不必重启。**连接正常时修改这些值不会主动触发重连。**

失败时的兜底：

- 某个插件的新配置不合法 → 该插件沿用旧配置（启动时就失败的保持停用），其余插件照常应用，
  日志列出未能应用的插件名。
- 配置文件本身解析失败 → 保留上一次有效配置，日志只给分类原因，不回显文件内容。
- 软链换指向、K8s ConfigMap 轮换（旧时间戳目录被删）都已处理：监听会先挂到新目录再重载，
  挂失败会定时重试，不会刷屏也不会永久错过变更。

---

## 5. 启动，以及怎么确认真的连上了

```bash
cd /opt/ipaas-agent
./ipaas-agent
```

终端里会看到 pterm 渲染的"IPaaS 本地网关"标题栏，然后是三种结论之一（`main.go`）：

```text
✔ 初始化成功                                          # 插件都起来了，且已连上钉钉
✘ 以下插件初始化失败、暂未启用: xxx。原因见 log1.txt…    # 有插件停用，其余照常
✘ 初始化完成，与服务器的连接将在后台重试                 # 进程活着但还没连上
```

后两种状态下网关都**不会退出**：建连按 **2 秒起、每次翻倍、上限 1 分钟**的退避持续重试，
前 6 次失败逐次记日志，之后每 10 次记一次并提示检查凭据 / 网络 / 代理；改对配置后下一次
重试自动接上，成功时界面提示已连接。每次建连最多等 **50 秒**（取接入点 5 秒 + 握手 45 秒），
代理无响应不会无限卡住。

`log1.txt` 里对应的成功标志是这两行：

```text
info    启动程序        buildTime=... gitCommit=... version=1.0.0
info    成功连接到服务器
```

`version=DEV` 说明这个二进制构建时没传 `-ldflags`（见 3.2）。

**首次连上之后的掉线由网关自己守护**：每 5 秒探活一次，发现断开就按同一套退避与 50 秒
建连时限重连，日志里留下 `与服务器的连接已中断，开始重连` 和 `连接中断后已重新连接到服务器`
（界面提示 `已连接到服务器`）。不使用长连接 SDK 的自动重连
——它重连时不设握手超时，走代理且代理无响应时会永远挂住，进程看着正常、云端一直离线。

连接空闲时按 **30 秒**发送一次 WebSocket 心跳（SDK 默认 120 秒），等 pong 5 秒。
静默断链（对端不再回包但 TCP 没断）最迟在心跳超时后被发现，加上探活与退避，恢复通常几十秒。

---

## 6. 在连接平台侧怎么用

控制台的操作路径以钉钉控制台为准，这里只讲网关这一侧的对应关系，方便你从一次失败的调用反查配置。

### 6.1 协议版本怎么区分

报文里的 `specVersion` 决定走哪套解析（`pkg/plugins/v1/wrapper.go`）：

- `2.0`：`specVersion` 和 `pluginName` 都在 `data` 里，由 `pluginName` 直接指定插件。
- `1.0`：`specVersion` 在 `headers` 里，靠 `headers.type`（`http` / `mysql`）路由。
- 识别不出版本的一律按 HTTP 处理。

坏报文（例如 `headers` 被下发成空字符串、数值超出 float64 范围）会被一致地拒掉，
不会 panic，也不会"首读失败回落 HTTP、二读却按 2.0 执行"。

### 6.2 内置的插件名

| 名字 | 作用 |
| --- | --- |
| `http_plugin` | HTTP 反向代理，转发到内网接口 |
| `mysql_plugin` | 在 MySQL 执行 SQL |
| `pgsql_plugin` | 在 PostgreSQL 执行 SQL |
| `mssql_plugin` | 在 SQL Server 执行 SQL |
| `oracledb_plugin` | 在 Oracle 执行 SQL |
| `proxy_mysql_plugin` | 协议 1.0 的旧版 MySQL 代理，读顶层 `mysql:` |
| `version_plugin` | 回报协议版本，返回 `{"name":"version_plugin","protocol_version":"2.0"}` |

协议 1.0 的 HTTP 报文还有一个二次路由：带上 header `x-ipaas-plugin-name: mysql_plugin`
（或其它插件名，键不区分大小写），可以让 1.0 的 HTTP 通道去调用数据库插件，结果会被包装成
HTTP 响应的形状（`pkg/plugins/http_plugin.go`）。这是内部约定，普通 HTTP 代理不要设置它。

### 6.3 数据库动作的报文与返回

平台请求里带的字段就是 `Body` 结构体的字段，最少是：

```json
{ "config_key": "default", "sql": "select id, name from demo limit 10" }
```

`config_key` 留空且 `allow_remote: true` 时，可以把 `host`/`port`/`user`/`password`/`database` 一起带进来。

返回结构固定为（`pkg/plugins/sql_executor.go` 的 `QueryResult`）：

```json
{
  "response": {
    "result": [ { "id": 1, "name": "demo" } ],
    "columns": ["id", "name"],
    "message": "success"
  }
}
```

`message` 成功时恒为 `success`，失败时是错误文本。关于 SQL 与结果有四点实际约束：

- 面向 **`SELECT`** 设计。走的是 `db.QueryContext`，`INSERT`/`UPDATE`/`DELETE` 会被执行，
  但响应里只有空结果集，**取不到受影响行数**。
- **一次只能一条语句**，`select 1; select 2` 这种分号多语句会被驱动拒绝。
- 某一行读取失败（典型是结果含 `NULL` 而列类型接收不了）时，这一行被跳过、其余行照常返回，
  `message` 仍是 `success`，`log1.txt` 里记一条 `部分行扫描失败已被跳过，返回的结果集不完整`
  警告。**这是历史行为，结果集可能不完整而云端看不出失败**，对行数敏感的场景请自行核对。
- 云端收到的错误文本里不会出现连接串和密码：含凭据的错误整条替换为固定文案并提示查看
  `log1.txt`；本地日志保留原始错误，只把密码打码为 `******`。

### 6.4 怎么确认"平台到网关"这条链路通了

1. 网关日志有 `成功连接到服务器`，说明回调 topic `/v1.0/ipaas/proxy/callback` 注册成功。
2. 在连接平台触发一次调用，网关 `log1.txt` 里应出现 `收到服务器消息:` 一行。
3. 有第 2 步的日志但结果不对 → 问题在本地执行（配置、可达性、SQL），看紧随其后的错误行。
4. 完全没有第 2 步的日志 → 请求根本没到网关，问题在应用凭证、连接平台侧配置或该 topic 的订阅。

---

## 7. 故障排查

先看 `log1.txt`（业务日志），`log2.txt` 是 SDK 的连接层日志。两个文件都在**工作目录**下，
**不轮转**，长期运行需自行清理（8.3）。日志等级固定 `Info`，代码里没有开关。

| 现象 / 日志关键字 | 原因 | 处理 |
| --- | --- | --- |
| `读取配置文件出错: Config File "config" Not Found` | 工作目录不对（3.3），或文件没命名成 `config.yaml`/`config.yml` | 启动前 `cd` 到配置所在目录；托管启动时设置工作目录 |
| `连接到服务器失败`，不断退避重试 | 凭证为空或错误、出网被拦、该走代理没配 | 核对 `auth.*`；`curl -v https://api.dingtalk.com`；需要时配 `auth.proxy` |
| 取接入点成功但一直握手失败 | 代理只放行了 `api.dingtalk.com:443`，没放行接入点返回的 wss 主机 | 代理白名单补上动态 wss 主机（4.3） |
| 启动即报代理配置错误 | `auth.proxy` 写了 `https://`、`socks5h://`、缺前缀、端口越界等 | 只用 `http://` 或 `socks5://`，按 README 的清单核对 |
| `LOCAL_AGENT_TARGET_FORBIDDEN` | HTTP 目标不在放行范围：默认只私网，回环与公网被拒 | 把目标写进 `plugins.http.allow_targets`，**并一并列出内网网段**（它替换默认规则） |
| HTTP 插件整个停用、启动界面列出插件名 | `allow_targets` 里有一项写错（带端口/URL/非法 IP） | 改对那一项，热更新自动恢复 |
| `LOCAL_AGENT_RESPONSE_TOO_LARGE` | 内网响应体超过 10 MB | 让接口分页或缩小返回体，上限不可配 |
| `LOCAL_AGENT_REDIRECT_LIMIT` | 重定向超过 10 跳 | 检查目标是否在循环跳转 |
| `LOCAL_AGENT_DB_TIMEOUT` | 本地 `timeout.db_ms` 期限到了 | 判断是后端确实慢还是值偏小，调大 `db_ms`（4.8） |
| 数据库报驱动原始超时错误（非上面这个码） | 驱动自带的更短期限先到，如 MSSQL 建连 15 秒 | 调大 `db_ms` 无效；MSSQL 可在 `less_common_parameters` 写 `connection timeout` |
| PGSQL 取数长时间挂住、没有超时报错 | pq 握手后清零连接期限，执行/取数不受 `db_ms` 约束 | 已知限制（4.8）；排查链路是否被中间设备吞包 |
| `未找到配置或不允许远程配置: xxx` | 平台没带 `config_key`，或带了但本地没有同名条目 | 让平台带上正确的 `config_key`，或按 4.6 打开 `allow_remote` |
| `mysql config xxx not found` / `未找到 MySQL 配置` | 用的是协议 1.0 的 MySQL 连接器，但没配顶层 `mysql:` | 按 4.9 补顶层 `mysql:` 配置 |
| `connection refused` / 连接超时 | 数据库地址或端口不可达 | 在**网关所在机器**上 `telnet host port` 验证，不要用办公网笔记本验证 |
| `Access denied for user` | 账号、密码或库名不对 | 注意密码里的 YAML 特殊字符（4.5）；先在网关本机用同名账号连一次 |
| 数据库连接失败且库名里带 `?` | `database` 夹带了连接参数，1.0.0 起不再支持 | 库名只填库名；MSSQL 参数改写到 `less_common_parameters` |
| 连接过一会儿断，之后又自愈 | NAT/防火墙静默掐断，由心跳 + 探活发现后重连 | 正常行为；若频繁断开检查中间设备的会话超时 |
| `解析 ... 配置出错` | YAML 结构不符合 `plugins.{库名}` 的列表格式 | 检查缩进；列表项必须以 `-` 开头；顶层键不可重复 |
| 平台侧长时间无响应 | 数据库查询或 HTTP 卡住 | HTTP 有 55 秒硬上限；数据库按 4.8 的逐驱动口径判断 |

排查连接层细节时，直接在 `log2.txt` 里找 SDK 的心跳与重连记录，它比 `log1.txt` 更贴近底层。
贴日志求助前记得把密码、Secret 打码。

---

## 8. 长期运行

> 本节的服务化写法是通用模板，本仓库未做真机验证。可以依赖的事实只有两条：网关必须**先设好
> 工作目录**（3.3）；可靠的观测面是 `log1.txt` / `log2.txt`，终端输出只是给人看一眼。

### 8.1 Linux：systemd

```ini
# /etc/systemd/system/ipaas-agent.service
[Unit]
Description=DingTalk iPaaS local gateway
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=nobody
WorkingDirectory=/opt/ipaas-agent
ExecStart=/opt/ipaas-agent/ipaas-agent
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
systemctl daemon-reload
systemctl enable --now ipaas-agent
systemctl status ipaas-agent
```

`WorkingDirectory` 是关键的一行，缺了它就等于踩进 3.3 那个坑。

### 8.2 Windows：任务计划程序

```powershell
$action  = New-ScheduledTaskAction -Execute 'D:\ipaas-agent\ipaas-agent.exe' `
                                  -WorkingDirectory 'D:\ipaas-agent'
$trigger = New-ScheduledTaskTrigger -AtStartup
$setting = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries `
          -DontStopIfGoingOnBatteries -RestartCount 999 `
          -RestartInterval (New-TimeSpan -Minutes 1)
Register-ScheduledTask -TaskName ipaas-agent -Action $action -Trigger $trigger `
          -Settings $setting -User 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
Start-ScheduledTask -TaskName ipaas-agent
```

`-WorkingDirectory` 同样是必填项。图形界面里对应的字段是任务属性的"起始于(可选)"。

### 8.3 日志、升级与回滚

- 日志不轮转，建议挂 logrotate 或计划任务按大小/天数切分。网关以追加方式打开文件，在 Linux
  上轮转时直接删除正在写的文件不会让进程出错，但新内容会写进已删除的 inode，所以轮转后需要
  重启一次才会重新打开。
- 网关没有连接池和其它常驻状态，随时可以直接结束进程再启动，不影响平台侧已有配置。
- 升级：备份二进制和 `config.yaml` → 替换二进制 → 启动 → 确认 `log1.txt` 出现
  `成功连接到服务器`。回滚就是把二进制换回去。
- **升级到 1.0.0 前先核对这几处行为变化**（详见 release_notes 与 README）：
  HTTP 默认只放行私网；`database` 不能再夹带连接参数；`timeout.db_ms` 不能关闭；
  `timeout.http_default_ms` / `http_max_ms` 从未生效；内网 HTTP 转发不再读环境变量代理。
  回滚到旧版本时这些限制会消失，但配置里的新键会被忽略（不报错）。

---

## 9. 开发与测试

```bash
gofmt -l .          # 应无输出
go build ./...
go vet ./...
go test ./...
```

`go test ./...` 默认只跑不依赖外部服务的用例，四个数据库插件的用例会**跳过**而不是失败，
这样在没有数据库实例的机器上（包括 CI）结果是干净的。准备好真实实例后显式开启：

```bash
export IPAAS_AGENT_DB_TEST=1
go test ./...
```

开启后如果库、账号、表结构缺任何一项，会以**失败**明确报出来，不会被静默跳过。

发布流水线（`.github/workflows/action.yml`）分三个 job：`test`（gofmt + vet + `go test -race`）
→ `build`（5 个平台交叉编译，CGO 关闭）→ `release`（打 tag 时创建 Release）。
`test` 不通过就不会构建，带着失败用例发不出去。触发条件是 `v*` / `pre-*` 形式的 tag，
产物版本号取自 tag 名并剥掉前导 `v`。也可以在 Actions 页面手动触发（`workflow_dispatch`）
只重建产物：此时没有 tag，版本号回落 `manual-<短 SHA>`，**不创建 Release**。

---

## 10. 当前已知限制

以下限制确实存在，按最小改动原则未改动：

- 数据库插件每次动作新建连接、用完关闭，没有连接池；高频调用时建连开销会体现在耗时日志里。
- PostgreSQL 固定 `sslmode=disable`，无法开启 TLS；执行与取数阶段不受 `timeout.db_ms` 约束。
- 部分行扫描失败被跳过时仍按 `success` 返回，只在本地日志记警告（6.3）。
- 数据库动作面向查询设计，写操作拿不到受影响行数。
- 日志不轮转、等级固定 `Info`、没有输出到 stdout 的开关。
- 配置只认工作目录下的 `config.yaml`/`config.yml`，不支持命令行指定路径。
- HTTP 响应体 10 MB 上限、55 秒超时上限、10 跳重定向上限都不可配。
- `auth.clientID` / `clientSecret` / `openAPIHost` / `proxy` 改动后不会主动重连，
  要等下一次掉线重连才生效（4.10）。

需要帮助时可以在 [issue 区](https://github.com/open-dingtalk/ipaas-agent/issues) 提问，并附上
`log1.txt` 中相关时间段的片段（记得先把密码、Secret 打码）。
