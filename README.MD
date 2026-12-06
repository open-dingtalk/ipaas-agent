# ipaas-gateway

`ipaas-gateway` 是一个基于钉钉开放平台stream能力构建的系统。它允许用户在本地部署客户端代理（agent），以提供反向代理服务，连接内部服务与钉钉开放平台。

## 配置文件说明

`ipaas-gateway` 使用 YAML 格式的配置文件来配置代理的行为。配置文件中包含以下部分：

### 一个完整的配置文件示例

```yaml
client:
  client_id: dingeypapxxxxxxxxxxx
  client_secret: xxxxxxxxxx7mQjlIF7q6YiFitxxxxxxxxxxxxxxxxxxxx
plugins:
  mssql:
    - host: localhost
      port: 1433
      user: sa
      password: sa123456A
      database: TestDB
      config_key: sqlServer
  mysql:
    - host: localhost
      port: 3306
      user: root
      password: root
      database: example
      config_key: default
  oracledb:
    - host: localhost
      port: 1521
      user: system
      password: example
      sid: FREE
      config_key: oracaldb
auth:
  mssql:
    allow_remote: true
  mysql:
    allow_remote: true
  pgsql:
    allow_remote: true
  # 只在需要走代理出网时填写，仅支持 http:// 与 socks5://
  proxy: ""
timeout:
  db_ms: 60000
```

### client 配置

- `client_id`: 你的钉钉开放平台应用的客户端ID（AppKey），可以在钉钉开发者后台获取。
- `client_secret`: 该应用的客户端密钥（AppSecret），同样在钉钉开发者后台获取。

这两个字段是**必须的**，因为它们用于身份验证和与钉钉开放平台的通信。

### mysql 配置

配置文件中 `plugins.mysql` 部分是用来定义数据库连接的，它可以包含多个数据库配置（列表格式）。每个数据库配置包括以下字段：

- `host`: 数据库服务器的主机名或IP地址。
- `port`: 数据库服务器的端口号。
- `user`: 用于连接数据库的用户名称。
- `address`: 兼容保留字段，当前版本建连**不使用**它，连接地址由 `host` 和 `port` 决定。
- `password`: 用于连接数据库的密码。
- `database`: 要连接的数据库名。**只能是库名**：早期版本允许在这里夹带 `?parseTime=true&loc=Local` 这类连接参数，现在这些参数会被当作库名的一部分（连接失败），不再生效。
- `config_key`: 此数据库配置的引用键名，用于在代码中引用特定数据库配置。

> 协议 1.0 的旧 MySQL 动作读的是**顶层** `mysql` 配置（不在 `plugins` 下），字段名也不同：`addr`（`hostname:port`）、`username`、`password`、`database`、`config_key`。两套键不通用，按上面的 `plugins.mysql` 填写只对协议 2.0 的动作生效。

鉴权配置：

- `auth.mysql.allow_remote`: 是否允许远程配置。如果设置为 `true`，则允许连接平台传入临时配置；如果设置为 `false`，则只允许本地配置文件的设置。

### mssql 配置

配置文件中 `plugins.mssql` 部分是用来定义数据库连接的，它可以包含多个数据库配置（列表格式）。每个数据库配置包括以下字段：

- `host`: 数据库服务器的主机名或IP地址。也接受 SSMS / JDBC 文档里的 ADO 写法：`tcp:10.0.0.1`、`10.0.0.1,1433`、`10.0.0.1\实例名`；`host` 里自带的端口会被下面的 `port` 覆盖。
- `port`: 数据库服务器的端口号。
- `address`: 兼容保留字段，当前版本建连**不使用**它，连接地址由 `host` 和 `port` 决定。
- `user`: 用于连接数据库的用户名称。
- `password`: 用于连接数据库的密码。
- `database`: 要连接的数据库名。只能是库名，不能夹带连接参数；连接参数写在下面的 `auth.mssql.less_common_parameters`。
- `config_key`: 此数据库配置的引用键名，用于在代码中引用特定数据库配置。

鉴权配置：

- `auth.mssql.allow_remote`: 是否允许远程配置。如果设置为 `true`，则允许连接平台传入临时配置；如果设置为 `false`，则只允许本地配置文件的设置。
- `auth.mssql.less_common_parameters`: 不常用的连接参数，`k=v;k=v` 形式，例如 `encrypt=disable;tlsmin=1.0`。键不区分大小写，同名键后者覆盖前者。写错时（例如 `encrypt=disabled`）云端只会收到"数据库连接参数无效"，驱动给出的原始原因写在本地 `log1.txt`。

### pgsql 配置

配置在 `plugins.pgsql` 下，字段与 `plugins.mysql` 相同（`host` / `port` / `user` / `password` / `database` / `config_key`，`address` 同样是建连不使用的兼容保留字段），`database` 同样只能是库名，`?sslmode=disable` 这类参数不再从库名里读取。

鉴权配置：

- `auth.pgsql.allow_remote`: 是否允许远程配置，含义同上。

### oracledb 配置

配置文件中 `plugins.oracledb` 部分是用来定义数据库连接的，它可以包含多个数据库配置（列表格式）。每个数据库配置包括以下字段：

- `host`: 数据库服务器的主机名或IP地址。
- `port`: 数据库服务器的端口号。
- `address`: 兼容保留字段，当前版本建连**不使用**它，连接地址由 `host` 和 `port` 决定。
- `user`: 用于连接数据库的用户名称。
- `password`: 用于连接数据库的密码。
- `service_name`: 数据库的服务名。与 `sid` 二选一。
- `sid`: 数据库的SID。与 `service_name` 二选一。
- `config_key`: 此数据库配置的引用键名，用于在代码中引用特定数据库配置。

鉴权配置：

- `auth.oracledb.allow_remote`: 是否允许远程配置。如果设置为 `true`，则允许连接平台传入临时配置；如果设置为 `false`，则只允许本地配置文件的设置。

### 数据库动作的错误与结果

- 云端收到的错误信息里不会出现连接串和密码：错误文本一旦包含凭据，整条替换为固定文案并提示查看 `log1.txt`；本地日志保留原始错误，只把密码打码为 `******`。
- 超时 / 取消有固定错误码，便于云端识别：
  - `LOCAL_AGENT_DB_TIMEOUT`：从建立连接到取完结果的总时长超过 `timeout.db_ms`，整次动作按失败返回，**不会**返回取了一半的结果。只有本地网关自己的期限到了才给这个码；驱动自带的、比 `timeout.db_ms` 更短的期限（例如 MSSQL 默认 15 秒的拨号超时、`less_common_parameters` 里显式写的 `connection timeout`）到期时返回驱动原始错误，调大 `timeout.db_ms` 对这类失败无效。
  - `LOCAL_AGENT_DB_CANCELED`：回调上下文被取消（例如长连接断开）。
- 某一行读取失败（典型情况是 MSSQL / PGSQL / Oracle 结果里含 `NULL`，而列类型无法接收 `NULL`）时，这一行被跳过、其余行照常返回，并在 `log1.txt` 里记一条 `部分行扫描失败已被跳过` 的警告。这是历史行为，升级前也如此，只是之前没有日志。

### http 插件（本地网关转发的 HTTP 动作）

- **目标限制（默认仅内网）**：默认只允许访问私网地址（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`fc00::/7`）。回环地址（`127.0.0.1`、`localhost`）、链路本地地址和公网地址默认**拒绝**，错误码 `LOCAL_AGENT_TARGET_FORBIDDEN`。
- `plugins.http.allow_targets`：字符串列表，每项是主机名、IP 或 CIDR（不支持通配符、端口、URL）。**配置后替换默认规则而非追加**，只有列出的目标可以访问；需要同时放行内网的，把内网网段也列进去：

  ```yaml
  plugins:
    http:
      allow_targets:
        - 10.0.0.0/8
        - erp.internal
        - 127.0.0.1
  ```

  - 列表里有一项写错（例如 `10.0.0.256`、带端口或 URL）时，整个 HTTP 插件停用并在启动界面 / 日志提示，改对后热更新自动恢复。
  - 域名解析出多个地址时，任一地址通过即放行，建连时只会连向通过校验的地址。
  - 各云厂商的实例元数据 / 凭据端点（`169.254.169.254`、`169.254.170.2`、`169.254.170.23`、`fd00:ec2::254`、`fd00:ec2::23`、`fd20:ce::254`、`100.100.100.200`、`169.254.0.23`、`168.63.129.16`）始终拒绝，写进白名单也无效。
  - 重定向逐跳重新校验，最多 10 跳（`LOCAL_AGENT_REDIRECT_LIMIT`）。
- 响应体上限 10 MB，超过返回 `LOCAL_AGENT_RESPONSE_TOO_LARGE`。
- 转发内网请求时**不读取**环境变量代理（`HTTP_PROXY` 等），`auth.proxy` 也只用于连接钉钉，不用于内网请求。
- 请求失败时云端只收到分类后的固定文案；DNS、拒绝连接、TLS 等具体原因写在 `log1.txt`。

### timeout 配置

- **HTTP 动作**：超时由连接平台随每次请求下发，**单位毫秒**（协议 1.0 与 2.0 相同）；平台没有下发或下发 0 时按 10 秒，上限 55 秒（超过按 55 秒执行）。本地配置文件不能修改这两个值；早期文档里出现过的 `timeout.http_default_ms` / `timeout.http_max_ms` 从未生效，写了会在日志里提示可以删除。
- `timeout.db_ms`（默认 `60000`，可省略）：一次数据库动作的超时时间，单位毫秒，允许范围 `1000` ~ `3600000`。写 `0` 或省略等于默认值；超出范围按就近的边界生效并在日志提示。**不能关闭**：超过 60 秒的查询如需放行，请调大这个值。
  - 它能约束到哪些阶段取决于驱动，**并不是建连、握手、执行、取结果四个阶段都受约束**：
    - MySQL：建连、执行、取结果都受约束，期限到期即断开连接。
    - MSSQL：执行与取数由驱动的连接级读写期限约束（默认取这个值）；建连另有驱动自带的 15 秒期限，先到先报。
    - Oracle：执行与取数由驱动按这个值换算出的 `TIMEOUT` 给每次网络读写设期限。
    - PGSQL：**只有建连与握手受约束**。pq 的 `connect_timeout` 在握手结束后就把连接期限清零，执行与取数阶段没有驱动级期限；期限到期只是另开一条连接向服务端发取消请求，并不关闭正在读的那条连接。链路被中间设备吞包时取消请求送不到，取数会一直阻塞，这次回调挂住的时间不受这个值约束。
  - PGSQL 的握手与 Oracle 的每次网络读写由驱动按"秒"计时，不足 1 秒的部分向上取整；MSSQL 在 `less_common_parameters` 里显式写了 `connection timeout` 时，连接级读写期限以用户配置为准。
  - 驱动自带的更短期限先到时（例如 MSSQL 建连的 15 秒），返回的是驱动原始错误而不是 `LOCAL_AGENT_DB_TIMEOUT`，调大 `timeout.db_ms` 不起作用。
  - MySQL 超时后本地网关会断开连接，但服务端的查询可能继续执行到结束；MSSQL / Oracle 会通知服务端取消；PGSQL 的取消请求只有在链路正常时才能送达。

### 代理与重连

- **`auth.proxy`：连接钉钉开放平台使用的代理地址。** 三个入口按优先级取值，高优先级非空即生效：

  1. 环境变量 `IPAAS_AGENT_AUTH_PROXY`——**优先于配置文件**，便于容器 / K8s 注入
  2. 配置文件 `auth.proxy`——推荐写法
  3. 配置文件 `client.proxy`——旧版本兼容写法，不建议再用

  ```yaml
  auth:
    proxy: http://127.0.0.1:7890              # HTTP 代理
    # proxy: socks5://127.0.0.1:1080          # SOCKS5 代理
    # proxy: http://user:pass@10.0.0.1:8080   # 带账号密码的 HTTP 代理
  ```

  - 只接受 `http://` 与 `socks5://` 两种协议。主机必填；端口可省略（http 按 80、socks5 按 1080），写了则必须在 1 ~ 65535。
  - 以下写法**启动即报错**，不会带着半可用的配置去重试：`https://`、`socks5h://`、`socks4://`、`socks4a://`；缺协议前缀（`127.0.0.1:7890`）；少了 `//`（`http:127.0.0.1:7890`）；主机为空（`http://:7890`）；端口越界。
  - 为什么只放这两种：与钉钉的长连接分两步建立——先用 net/http 取接入点，再拨 WebSocket。`https://`、`socks4://` 这类写法第一步能过、第二步必挂，表现是"取到了接入点却永远连不上"，很难从报错反推原因，所以在建连之前就拦下来。
  - **代理侧要放行 CONNECT 到 `api.dingtalk.com:443`（或 `auth.openAPIHost` 指定的主机），以及接入点响应里动态返回的 wss 主机。** 只白名单前者会出现"取接入点成功、握手失败"。
  - 生效标志：log1.txt 与控制台出现 `使用代理连接钉钉开放平台 proxy=http://127.0.0.1:7890`，仅在首次出现或代理发生变化时提示一次。日志里只有协议和主机，不会有账号密码；地址写错时的报错也是固定文案，不回显原始配置。
  - 留空表示不使用配置文件里的代理；此时与钉钉的连接仍会遵循系统环境变量 `HTTPS_PROXY` / `HTTP_PROXY`（如有）。要确定性直连，需把这两个环境变量也清掉。
  - **作用范围只有"连钉钉"这一个方向**：内网 HTTP 动作转发不走 `auth.proxy`、也不读环境变量代理；数据库连接同样直连内网。内网可达性要另外保证。
- **连接与重试**：每次建连最多等 50 秒（取接入点 5 秒 + 握手 45 秒），超过按失败处理。启动时连不上钉钉不再退出进程，而是按 2 秒起、上限 1 分钟的指数退避持续重试，前 6 次失败逐次记日志，之后每 10 次记一次，并提示检查 `auth.clientID` / `auth.clientSecret` / 网络 / `auth.proxy`；改对配置后下一次重试自动接上，成功时在界面提示"已连接到服务器"。
  - 启动界面：有插件初始化失败或尚未连上钉钉时不再显示"初始化成功"，而是列出未启用的插件名或提示连接在后台重试。
  - 首次连上之后掉线由网关自己守护：每 5 秒探活一次，发现断开就按上面同一套退避与建连时限重连，日志里会留下"连接已中断，开始重连"和"已重新连接"。**不使用长连接 SDK 的自动重连**——它重连时不设握手超时，走代理且代理无响应时会一直挂住，进程看着正常、云端却一直离线。
  - 静默断链（对端不再回包但 TCP 没断）最迟在心跳超时后被发现：30 秒心跳间隔 + 5 秒等 pong，再加探活与重连退避，恢复通常需要几十秒。
  - 重连时会重新读取配置，所以运行期间改对 `auth.clientID` / `auth.clientSecret` / `auth.proxy` 后，下一次掉线重连就能生效，不必重启；连接正常时修改这些值不会主动重连。
- 连接空闲时按 30 秒发送一次 WebSocket 心跳，避免被 NAT 或防火墙静默掐断后一直挂在死连接上。

### 配置热更新

配置文件保存后自动重新加载，不需要重启：

- 某个插件的新配置不合法时，该插件沿用旧配置（启动时就失败的插件保持停用），其余插件照常应用新配置，日志里会列出未能应用的插件名。
- 配置文件本身解析失败时保留上一次有效的配置；日志只给出"第几行 YAML 有问题"等分类原因，不回显文件内容。

## 如何使用

在你的项目目录中添加一个名为 `config.yml` 的配置文件，根据上述字段填写对应的信息。例如：

```yaml
client:
  client_id: dingeypapxxxxxxxxxxx
  client_secret: xxxxxxxxxx7mQjlIF7q6YiFitxxxxxxxxxxxxxxxxxxxx
plugins:
  mssql:
    - host: localhost
      port: 1433
      user: sa
      password: sa123456A
      database: TestDB
      config_key: sqlServer
```

> 确保 `client` 部分包含有效的 `client_id` 和 `client_secret`，`plugins` 下对应数据库的部分包含正确的连接信息。

## 部署

1. 进入[钉钉开放平台](https://open-dev.dingtalk.com/#/)，创建一个新的应用，并获取 `client_id` 和 `client_secret`。
2. 进入[Release](https://github.com/open-dingtalk/ipaas-agent/releases)页面，下载最新版本的 `ipaas-agent` 本地网关。请选择适合你操作系统的版本。
3. 将 `config.yaml` 配置文件放在本地网关程序的根目录下。
4. 启动代理，并确保它可以连接到钉钉开放平台以及配置的内部服务。

## 日志

在同一目录下，会产生 `log1.txt` 和 `log2.txt` 两个日志文件。

## 开发

### 运行测试

`go test ./...` 默认只跑不依赖外部服务的用例。四个数据库插件的用例需要按上面的配置准备好真实实例以及固定的库名、账号和表结构，默认跳过；准备好之后显式开启：

```powershell
$env:IPAAS_AGENT_DB_TEST = "1"
go test ./...
```

端口在监听不等于那就是用例需要的实例：库名、账号、表结构缺任何一项都会以失败报出来，而不是被跳过。

## 需要帮助？

如果你有任何疑问或需要帮助，可以查阅钉钉开放平台的文档，或者在项目的 issue 区提问。

