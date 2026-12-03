# OSSTunnel Go

通过匿名对象存储中转 TCP 的 HTTP 代理。一个 Go 可执行文件，只有标准库依赖；支持普通 HTTP 代理及 HTTPS `CONNECT`。

## 功能

- 双端使用一个预共享 UUID v4，自动派生加密密钥和通道前缀。
- 使用匿名 PUT、HEAD、GET、DELETE，不需要 AK/SK、厂商 SDK 或 LIST 权限。
- AES-256-GCM 加密数据、握手和 ACK，对象键参与完整性校验。
- 支持域前置，HTTP Host、TLS SNI 和 TCP 连接地址可独立配置。
- 双向并发批次、累计 ACK、连接复用和有限缓存，支持 TCP 半关闭。
- 支持 Linux、Windows、macOS 的 amd64 和 arm64 平台。

## 工作方式

```mermaid
flowchart LR
    A[浏览器 / curl] -->|HTTP 代理 / CONNECT| B[client：本地监听]
    B <-->|加密对象：PUT / HEAD / GET / DELETE| C[匿名 OSS 桶]
    C <-->|加密对象：PUT / HEAD / GET / DELETE| D[server：TCP 出口]
    D <-->|TCP，远端解析 DNS| E[目标网站]
```

## 运行

要求 Go 1.22 或更新版本。两端都需要访问同一个允许匿名 **PUT、GET、HEAD、DELETE** 的桶；不需要 LIST、COPY、AK/SK 或厂商 SDK。桶应使用可及时读取新对象的直接入口，避免缓存旧对象或 404 的 CDN。

```sh
mkdir -p bin
go build -trimpath -ldflags '-s -w' -o bin/osstunnel ./cmd/osstunnel
./bin/osstunnel keygen
```

把 `keygen` 输出的随机 UUID v4 配置到两端。只需要一个共享 UUID，不再配置独立密钥或通道名。必填的 `-uuid` 参数或 `OSSTUNNEL_UUID` 环境变量均可用；两端必须一致。严格要求标准 UUID v4 格式，拒绝任意字符串、旧的 64 位十六进制密钥、UUID v1 等类型，大小写不影响身份。

```sh
export OSSTUNNEL_UUID='这里填入 keygen 输出的 UUID'

# 先检查当前机器的匿名权限、加密读写和连接路径。
./bin/osstunnel check -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com

# 远端机器：提供 TCP 出口。
./bin/osstunnel server \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com

# 本地机器：启动 HTTP 代理。
./bin/osstunnel client \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
  -listen 127.0.0.1:8080

curl --noproxy '' -x http://127.0.0.1:8080 http://example.com/
curl --noproxy '' -x http://127.0.0.1:8080 https://example.com/
```

在本地和远端机器分别设置相同的 `OSSTUNNEL_UUID`。也可以直接向命令传入 `-uuid '生成的 UUID'`。Windows PowerShell 使用 `$env:OSSTUNNEL_UUID = '生成的 UUID'`，并将本机输出文件名改为 `bin/osstunnel.exe`。

一个 UUID 对应一对 client/server，最多同时承载 128 个 TCP 连接。多对实例分别运行 `keygen`，使用不同 UUID。格式校验无法保证用户不会重复配置 UUID：相同 UUID 仍代表同一身份，多个客户端共用会冲突。连接中断后，本地 client 退出，重新启动即可创建新会话；server 会在旧会话超时后等待新 client。当前不实现连接恢复、UDP、SOCKS 或后台管理功能。

## 命令与参数

| 命令 | 用途 |
| --- | --- |
| `keygen` | 生成随机 UUID v4，不需要其他参数 |
| `check` | 检查匿名权限、加密读写及所选连接路径，清理测试对象 |
| `server` | 等待握手，作为 TCP 出口连接目标网站 |
| `client` | 握手后启动本地 HTTP 代理 |

`client -h`、`server -h`、`check -h` 查看对应帮助。

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-bucket` | 必填 | 包含桶域名的完整 HTTP/HTTPS URL，可带路径前缀 |
| `-uuid` | `OSSTUNNEL_UUID` | 必须为 UUID v4，两端一致，每对实例使用不同值 |
| `-front` | 空 | 前置域名及可选端口，控制 TLS SNI 和默认连接地址 |
| `-connect` | 空 | 仅覆盖 TCP 连接地址，格式为 `host:port` |
| `-listen` | `127.0.0.1:8080` | 本地代理地址，仅 client 使用 |
| `-parallel` | `4` | 每方向并行批次数，范围 1–32，仅 client 配置 |
| `-batch-size` | `262144` | 批次上限，单位字节，范围 32781–4194304，仅 client 配置 |
| `-poll` | `20ms` | 最小轮询间隔，范围 1ms–1s，两端可独立设置 |
| `-flush` | `10ms` | 非满批次刷新间隔，大于 0 且不超过 1s，仅 client/server 使用 |
| `-peer-timeout` | `60s` | 无入站批次时断开会话的超时，至少 15s |

底层对象请求每次最多等待 10 秒。网络错误、408、429 和 5xx 最多尝试 4 次，永久错误立即返回。

## 加密与对象名

加密默认开启且不能关闭。从 UUID 的 16 字节二进制表示派生 32 字节 AES 密钥，使用 AES-256-GCM、每次 PUT 随机生成的 96 位 nonce 和 128 位认证标签。随机 UUID v4 有 122 位随机熵，派生为 256 位密钥不会提高其熵，因此应使用 `keygen` 随机生成，不能把可预测的值当作 UUID。对象正文仅包含 nonce 和密文，不保留明文协议标识。数据批次、握手和累计 ACK 都加密；对象键参与认证，挪动或篡改密文会导致验证失败。一次 PUT 的内部重试复用相同密文。

通道目录仅由派生密钥计算，每个会话使用额外的随机 128 位目录：

```text
AES 密钥 = SHA256("osstunnel-v2/aes256/" || UUID 的 16 字节二进制)
通道前缀 = hex(HMAC-SHA256(AES 密钥, "osstunnel-v2/namespace")[0:16])
```

对象布局如下：

```text
<通道哈希>/hello                       # 加密的会话请求
<通道哈希>/<随机会话>/ready             # 加密的会话响应
<通道哈希>/<随机会话>/up/000...001      # 本地 → 出口
<通道哈希>/<随机会话>/down/000...001    # 出口 → 本地
<通道哈希>/<随机会话>/up/ack            # 加密累计确认
<通道哈希>/<随机会话>/down/ack
```

客户端将加密会话请求 PUT 到固定的 `<通道前缀>/hello`。服务端每 250 ms HEAD，入口存在且 ETag 变化时才 GET、解密并写入随机目录中的 `ready`。客户端每 100 ms HEAD `ready`，存在后 GET、解密并核对内容，随后删除 `hello` 和 `ready`，开始双向数据传输。每次启动会话目录都不同，固定入口不需要 LIST 发现。

这能避免直接读取内容和猜测通道路径，**不能阻止匿名 LIST 扫描**。若桶允许 LIST，对象名称、大小和时间仍可见；公开写删也允许第三方破坏对象，加密不提供桶访问控制。数据收到确认后删除，握手完成后删除控制对象，退出时尽力删除 ACK。硬退出或连接异常可能留下少量对象，可用桶的生命周期规则按独立前缀清理；生命周期应长于活跃会话。

## 域前置

使用 HTTPS 桶地址时支持把 HTTP Host、TLS SNI 和 TCP 连接地址分开：

| 配置 | 控制内容 |
| --- | --- |
| `-bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com` | 对象路径与 HTTP Host |
| `-front FRONT-HOST` | TLS SNI，默认也连接这个域名的 443 端口 |
| `-front FRONT-HOST:PORT` | SNI 仍为域名，TCP 使用指定端口 |
| `-connect ENTRY-HOST:443` | 可选，仅覆盖 TCP 地址；也可填写 IP 或 `[IPv6]:端口` |

以下 `FRONT-HOST` 是占位符，需要替换为实际可用的前置域名：

```sh
./bin/osstunnel check \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
  -front FRONT-HOST

# 需要指定入口节点时：连接 ENTRY-HOST，TLS SNI 是 FRONT-HOST，Host 是桶域名。
./bin/osstunnel check \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
  -front FRONT-HOST -connect ENTRY-HOST:443
```

检查成功后，在相应机器的 `client` 或 `server` 命令上附加同样参数。两端可以选择不同连接路径，例如 server 使用桶的内网地址，client 使用公开入口。

TLS 证书始终按 SNI 域名验证，不提供跳过校验的开关；HTTP Host 始终保留桶地址。实际入口必须允许这种 SNI/Host 组合并能路由到桶，任意前置域名不一定可用。本项目已用本地 TLS 服务验证三者分离及证书校验，尚未验证真实阿里云入口。

## 吞吐设计

吞吐主要受对象请求的往返延迟、限流和带宽影响，传输层采用以下策略：

| 关注点 | 实现 |
| --- | --- |
| 轮询等待 | 活跃时短间隔轮询，空闲时退避至 250 ms |
| 每次请求的有效数据量 | 批量传输加密的二进制对象正文 |
| 分帧开销 | 9 字节帧头，最多 32 KiB 的 DATA 帧，保留任意二进制字节 |
| 并发传输 | 两个方向独立流水线，多个 HTTP 连接复用数据批次 |
| 连接建立开销 | 复用 HTTP/TLS 连接，关闭自动压缩及环境代理继承 |

每个方向有连续编号的不可变批次，多个 PUT/GET 可以同时进行，接收端按序交付。共享的加密 ACK 记录已交付到接收缓存的最大连续序号，发送端只有在 PUT 重试结束且收到 ACK 后才 DELETE，因此 PUT 已提交但响应丢失不会复活已删除的数据。ACK 可合并确认多个批次，发送窗口和接收缓存都有上限。

默认每方向并行 4 个批次、批次上限 256 KiB、10 ms 刷新、20 ms 活跃轮询。大文件可从以下参数开始调节：

```sh
./bin/osstunnel client \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
  -parallel 8 -batch-size 1048576 -poll 10ms
```

`-parallel` 和 `-batch-size` 由 client 在握手时传给 server。两端的 `-poll`、`-flush` 可独立设置；高吞吐时可在 server 上也设置 `-poll 10ms`。

更多并行和更大批次可摊薄请求往返开销，但受桶限流、网络带宽、内存和 PUT/GET/DELETE 延迟限制。多连接共享有序队列，某个连接长时间停止读取会影响同通道其他连接；这是保留简单实现的取舍。默认空闲时，两端合计约 40 次 GET/秒，包含条件 GET，另有每 3 秒的心跳、ACK 和清理请求；未建立会话的服务端每秒约 4 次 HEAD。这些都是请求，对象存储按实际计费规则收费。

### HEAD 与条件 GET

用 **ETag** 判断对象版本，不能依赖大小或 `Last-Modified`：加密 ACK 长度固定，时间戳也可能只有秒级精度。

| 读取方式 | 对象未变化 | 对象变化 |
| --- | --- | --- |
| 普通 GET | 1 次请求，传输正文 | 1 次请求，传输正文 |
| HEAD 后 GET | 1 次 HEAD，无正文 | 1 次 HEAD + 1 次 GET |
| GET + `If-None-Match` | 1 次请求，304，无正文 | 1 次请求，200，传输正文 |

当前握手对象使用 HEAD 检查存在及 ETag，减少重复正文和 404 XML。ACK 频繁变化且加密后仅 36 字节，采用条件 GET，避免变化时增加一次往返；数据批次是只读一次的不可变对象，直接并发 GET，避免每个批次多做一次 HEAD。

未变化时省去正文，不代表减少轮询次数、请求费或总流量：条件请求还会携带 ETag 头，ACK 很小时总字节数未必更少。没有 ETag 或忽略条件头的服务会退回正常 GET。所有变化后的正文仍需通过 AES-GCM 验证，HEAD 元数据不会被当作已确认数据。HEAD 与 GET 之间对象可能更新，因此缓存 GET 实际返回的 ETag，避免版本错位。

### 可复现性能测试

基准测试通过完整的本地 HTTP 代理下载 8 MiB 数据，两个方向均加密；模拟桶对每次请求加入 10 ms 延迟。Linux amd64、Go 1.22.2，三次运行的中位数：

| 并行批次 | 批次上限 | 活跃轮询 | 吞吐 MB/s |
| --- | --- | --- | --- |
| 1 | 256 KiB | 20 ms | 1.79 |
| 4（默认） | 256 KiB | 20 ms | 7.91 |
| 8 | 256 KiB | 20 ms | 15.51 |
| 8 | 1 MiB | 10 ms | 39.77 |

数值包含代理连接开销，使用十进制 MB/s；模拟结果用于比较传输参数，实际吞吐需要在所用 OSS 和网络环境中测量。

```sh
go test ./internal/tunnel -run '^$' -bench BenchmarkTransfer -benchtime=1x -count=3
```

## 构建

`check` 仅创建随机测试对象并清理，不会列举或修改其他对象。所有配置示例中的桶、前置域名和入口地址都需要替换为实际值。

```sh
# Linux / Windows / macOS，各自 amd64 和 arm64，输出到 bin/。
./scripts/build.sh

# 加密、域前置、代理、并发、重试、半关闭和退出测试。
go test -race ./...
go vet ./...
```

使用 `CGO_ENABLED=0` 构建，可直接复制对应平台的二进制文件，无需 JVM 或额外运行库。上述六个平台已完成交叉编译；竞态测试、`go vet` 和 Linux 二进制的 UUID 校验/生成、两对实例共用一个桶、HEAD/304、`check`、HTTP GET/POST、SIGTERM 退出检查均通过。Windows/macOS 尚未做原生运行验证。

## 代码结构

| 文件或目录 | 职责 |
| --- | --- |
| [cmd/osstunnel/main.go](cmd/osstunnel/main.go) | 命令解析、配置校验、实例启动和退出 |
| [internal/objectstore/](internal/objectstore/) | 匿名对象读写、AES-GCM、域前置、ETag、条件请求和重试 |
| [internal/tunnel/identity.go](internal/tunnel/identity.go) | UUID 生成与校验，密钥和目录派生 |
| [internal/tunnel/wire.go](internal/tunnel/wire.go) | 批次与 OPEN、READY、ERROR、DATA、FIN、RESET、PING 分帧 |
| [internal/tunnel/link.go](internal/tunnel/link.go) | 双向并发传输、累计 ACK、批次清理和对端超时 |
| [internal/tunnel/session.go](internal/tunnel/session.go) | 握手、HEAD 控制对象轮询、存储检查和会话清理 |
| [internal/tunnel/stream.go](internal/tunnel/stream.go) | `net.Conn` 流、截止时间、半关闭和接收缓存 |
| [internal/tunnel/peer.go](internal/tunnel/peer.go) | 多连接复用、远端 TCP 建连和双向转发 |
| [internal/tunnel/proxy.go](internal/tunnel/proxy.go) | HTTP 转发和 CONNECT 入口 |
| [internal/testbucket/](internal/testbucket/) | 内存模拟桶，供集成测试和基准测试使用 |
| [scripts/build.sh](scripts/build.sh) | 六个平台的交叉编译 |

## 开发与提交

修改功能时同时更新对应测试和文档。提交按功能分组，保持依赖顺序，例如对象存储、UUID 身份、传输协议、HTTP 代理、命令入口和构建脚本。每次只暂存当前功能所需的文件，构建产物位于被 Git 忽略的 `bin/`。

```sh
gofmt -w cmd internal
go test -race ./...
go vet ./...
git diff --check

# 示例：只暂存本次对象存储修改涉及的文件。
git add internal/objectstore/store.go internal/objectstore/store_test.go
git diff --cached
git commit -m 'fix(storage): 修复对象存储读写问题'
```

对象存储测试覆盖加密认证、匿名权限、域前置、重试和条件 GET；隧道测试覆盖 UUID、握手、并发 HTTP/HTTPS、CONNECT 缓冲字节、TCP 半关闭、截止时间和退出。性能测试使用模拟桶，可以通过调整批次大小、并行数和请求延迟观察行为。
