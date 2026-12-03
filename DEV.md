一个 UUID 对应一对 client/server，最多同时承载 128 个 TCP 连接。多对实例分别运行 `keygen`，使用不同 UUID。格式校验无法保证用户不会重复配置 UUID：相同 UUID 仍代表同一身份，多个客户端共用会冲突。连接中断后，本地 client 退出，重新启动即可创建新会话；server 会在旧会话超时后等待新 client。当前不实现连接恢复、UDP、SOCKS 或后台管理功能。

## 加密与对象名

加密默认开启且不能关闭。从 UUID 的 16 字节二进制表示派生 32 字节 AES 密钥，使用 AES-256-GCM、每次 PUT 随机生成的 96 位 nonce 和 128 位认证标签。随机 UUID v4 有 122 位随机熵，派生为 256 位密钥不会提高其熵，因此应使用 `keygen` 随机生成，不能把可预测的值当作 UUID。对象正文仅包含 nonce 和密文，不保留明文协议标识。数据批次、握手和累计 ACK 都加密；对象键参与认证，挪动或篡改密文会导致验证失败。一次 PUT 的内部重试复用相同密文。

通道目录仅由派生密钥计算，每个会话使用额外的随机 128 位目录：
    AES 密钥 = SHA256("osstunnel-v2/aes256/" || UUID 的 16 字节二进制)
    通道前缀 = hex(HMAC-SHA256(AES 密钥, "osstunnel-v2/namespace")[0:16])

对象布局如下：
    <通道哈希>/hello                       # 加密的会话请求
    <通道哈希>/<随机会话>/ready             # 加密的会话响应
    <通道哈希>/<随机会话>/up/000...001      # 本地 → 出口
    <通道哈希>/<随机会话>/down/000...001    # 出口 → 本地
    <通道哈希>/<随机会话>/up/ack            # 加密累计确认
    <通道哈希>/<随机会话>/down/ack

客户端将加密会话请求 PUT 到固定的 `<通道前缀>/hello`。服务端每 250 ms HEAD，入口存在且 ETag 变化时才 GET、解密并写入随机目录中的 `ready`。客户端每 100 ms HEAD `ready`，存在后 GET、解密并核对内容，随后删除 `hello` 和 `ready`，开始双向数据传输。每次启动会话目录都不同，固定入口不需要 LIST 发现。

这能避免直接读取内容和猜测通道路径，**不能阻止匿名 LIST 扫描**。若桶允许 LIST，对象名称、大小和时间仍可见；公开写删也允许第三方破坏对象，加密不提供桶访问控制。数据收到确认后删除，握手完成后删除控制对象，退出时尽力删除 ACK。硬退出或连接异常可能留下少量对象，可用桶的生命周期规则按独立前缀清理；生命周期应长于活跃会话。

## 吞吐设计

吞吐主要受对象请求的往返延迟、限流和带宽影响，传输层采用以下策略：

| 关注点        | 实现                                  |
| ---------- | ----------------------------------- |
| 轮询等待       | 活跃时短间隔轮询，空闲时退避至 250 ms              |
| 每次请求的有效数据量 | 批量传输加密的二进制对象正文                      |
| 分帧开销       | 9 字节帧头，最多 32 KiB 的 DATA 帧，保留任意二进制字节 |
| 并发传输       | 两个方向独立流水线，多个 HTTP 连接复用数据批次          |
| 连接建立开销     | 复用 HTTP/TLS 连接，关闭自动压缩及环境代理继承        |

每个方向有连续编号的不可变批次，多个 PUT/GET 可以同时进行，接收端按序交付。共享的加密 ACK 记录已交付到接收缓存的最大连续序号，发送端只有在 PUT 重试结束且收到 ACK 后才 DELETE，因此 PUT 已提交但响应丢失不会复活已删除的数据。ACK 可合并确认多个批次，发送窗口和接收缓存都有上限。

默认每方向并行 4 个批次、批次上限 256 KiB、10 ms 刷新、20 ms 活跃轮询。大文件可从以下参数开始调节：
    ./bin/osstunnel client \
      -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
      -parallel 8 -batch-size 1048576 -poll 10ms

`-parallel` 和 `-batch-size` 由 client 在握手时传给 server。两端的 `-poll`、`-flush` 可独立设置；高吞吐时可在 server 上也设置 `-poll 10ms`。

更多并行和更大批次可摊薄请求往返开销，但受桶限流、网络带宽、内存和 PUT/GET/DELETE 延迟限制。多连接共享有序队列，某个连接长时间停止读取会影响同通道其他连接；这是保留简单实现的取舍。默认空闲时，两端合计约 40 次 GET/秒，包含条件 GET，另有每 3 秒的心跳、ACK 和清理请求；未建立会话的服务端每秒约 4 次 HEAD。这些都是请求，对象存储按实际计费规则收费。

### HEAD 与条件 GET

用 **ETag** 判断对象版本，不能依赖大小或 `Last-Modified`：加密 ACK 长度固定，时间戳也可能只有秒级精度。

| 读取方式                  | 对象未变化         | 对象变化               |
| --------------------- | ------------- | ------------------ |
| 普通 GET                | 1 次请求，传输正文    | 1 次请求，传输正文         |
| HEAD 后 GET            | 1 次 HEAD，无正文  | 1 次 HEAD + 1 次 GET |
| GET + `If-None-Match` | 1 次请求，304，无正文 | 1 次请求，200，传输正文     |

当前握手对象使用 HEAD 检查存在及 ETag，减少重复正文和 404 XML。ACK 频繁变化且加密后仅 36 字节，采用条件 GET，避免变化时增加一次往返；数据批次是只读一次的不可变对象，直接并发 GET，避免每个批次多做一次 HEAD。

未变化时省去正文，不代表减少轮询次数、请求费或总流量：条件请求还会携带 ETag 头，ACK 很小时总字节数未必更少。没有 ETag 或忽略条件头的服务会退回正常 GET。所有变化后的正文仍需通过 AES-GCM 验证，HEAD 元数据不会被当作已确认数据。HEAD 与 GET 之间对象可能更新，因此缓存 GET 实际返回的 ETag，避免版本错位。

### 可复现性能测试

基准测试通过完整的本地 HTTP 代理下载 8 MiB 数据，两个方向均加密；模拟桶对每次请求加入 10 ms 延迟。Linux amd64、Go 1.22.2，三次运行的中位数：

| 并行批次  | 批次上限    | 活跃轮询  | 吞吐 MB/s |
| ----- | ------- | ----- | ------- |
| 1     | 256 KiB | 20 ms | 1.79    |
| 4（默认） | 256 KiB | 20 ms | 7.91    |
| 8     | 256 KiB | 20 ms | 15.51   |
| 8     | 1 MiB   | 10 ms | 39.77   |

数值包含代理连接开销，使用十进制 MB/s；模拟结果用于比较传输参数，实际吞吐需要在所用 OSS 和网络环境中测量。
    go test ./internal/tunnel -run '^$' -bench BenchmarkTransfer -benchtime=1x -count=3

## 构建

`check` 仅创建随机测试对象并清理，不会列举或修改其他对象。所有配置示例中的桶、前置域名和入口地址都需要替换为实际值。
    # Linux / Windows / macOS，各自 amd64 和 arm64，输出到 bin/。
    ./scripts/build.sh

    # 加密、域前置、代理、并发、重试、半关闭和退出测试。
    go test -race ./...
    go vet ./...

使用 `CGO_ENABLED=0` 构建，可直接复制对应平台的二进制文件，无需 JVM 或额外运行库。上述六个平台已完成交叉编译；竞态测试、`go vet` 和 Linux 二进制的 UUID 校验/生成、两对实例共用一个桶、HEAD/304、`check`、HTTP GET/POST、SIGTERM 退出检查均通过。Windows/macOS 尚未做原生运行验证。

代码结构

| 文件或目录                                                      | 职责                                          |
| ---------------------------------------------------------- | ------------------------------------------- |
| [cmd/osstunnel/main.go](cmd/osstunnel/main.go)             | 命令解析、配置校验、实例启动和退出                           |
| [internal/objectstore/](internal/objectstore/)             | 匿名对象读写、AES-GCM、域前置、ETag、条件请求和重试             |
| [internal/tunnel/identity.go](internal/tunnel/identity.go) | UUID 生成与校验，密钥和目录派生                          |
| [internal/tunnel/wire.go](internal/tunnel/wire.go)         | 批次与 OPEN、READY、ERROR、DATA、FIN、RESET、PING 分帧 |
| [internal/tunnel/link.go](internal/tunnel/link.go)         | 双向并发传输、累计 ACK、批次清理和对端超时                     |
| [internal/tunnel/session.go](internal/tunnel/session.go)   | 握手、HEAD 控制对象轮询、存储检查和会话清理                    |
| [internal/tunnel/stream.go](internal/tunnel/stream.go)     | `net.Conn` 流、截止时间、半关闭和接收缓存                  |
| [internal/tunnel/peer.go](internal/tunnel/peer.go)         | 多连接复用、远端 TCP 建连和双向转发                        |
| [internal/tunnel/proxy.go](internal/tunnel/proxy.go)       | HTTP 转发和 CONNECT 入口                         |
| [internal/testbucket/](internal/testbucket/)               | 内存模拟桶，供集成测试和基准测试使用                          |
| [scripts/build.sh](scripts/build.sh)                       | 六个平台的交叉编译                                   |
