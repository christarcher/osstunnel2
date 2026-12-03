# OSSTunnel2

[中文](README.md) | [English](README_EN.md)

使用Golang编写的，通过OSS中转TCP的隧道。支持普通 HTTP 及 HTTPS CONNECT。

## 功能

- 双端只需要填预共享 UUID v4 作为密钥，自动派生加密密钥和通道前缀。
- 使用匿名 PUT、HEAD、GET、DELETE，不需要 AK/SK、厂商 SDK 或 LIST 权限。
- AES-256-GCM 加密数据、握手和 ACK，对象键参与完整性校验。
- 支持域前置，HTTP Host、TLS SNI 和 TCP 连接地址可独立配置。
- 双向并发批次、累计 ACK、连接复用和有限缓存，支持 TCP 半关闭。

## 工作方式

```mermaid
graph LR
    A["浏览器 / curl"] -->|"HTTP 代理 / CONNECT"| B["client：本地监听"]
    B <-->|"加密对象：PUT / HEAD / GET / DELETE"| C["匿名 OSS 桶"]
    C <-->|"加密对象：PUT / HEAD / GET / DELETE"| D["server：TCP 出口"]
    D <-->|"TCP，远端解析 DNS"| E["目标网站"]
```

## 自动编译与下载

仓库的 [GitHub Actions](https://github.com/christarcher/osstunnel2/actions/workflows/build.yml) 在每次推送、Pull Request 或手动运行时，使用最新稳定版 Go 执行竞态测试和 `go vet`，然后调用 `scripts/build.sh` 交叉编译。

打开成功的运行记录，在页面底部 **Artifacts** 下载 `osstunnel-binaries`，其中包含以下三个二进制文件，以及 `SHA256SUMS` 校验文件：

| 平台 | 二进制文件 |
| --- | --- |
| Linux arm64 | `osstunnel-linux-arm64` |
| Linux amd64（x86-64） | `osstunnel-linux-amd64` |
| Windows x86-64（Go 中称为 amd64） | `osstunnel-windows-amd64.exe` |

构建产物保留 30 天；Linux 解压后需要执行 `chmod +x osstunnel-linux-<架构>`。

工作流配置位于 [.github/workflows/build.yml](.github/workflows/build.yml)，无需配置 Secrets。手动编译时，在上述 Actions 页面点击 **Run workflow**。

## 运行

要求 Go 1.22 或更新版本。两端都需要访问同一个允许匿名 **PUT、GET、HEAD、DELETE** 的桶；不需要 LIST、COPY、AK/SK 或厂商 SDK。桶应使用可及时读取新对象的直接入口，避免缓存旧对象或 404 的 CDN。

| 命令       | 用途                        |
| -------- | ------------------------- |
| `keygen` | 生成随机 UUID v4，不需要其他参数      |
| `check`  | 检查匿名权限、加密读写及所选连接路径，清理测试对象 |
| `server` | 等待握手，作为 TCP 出口连接目标网站      |
| `client` | 握手后启动本地 HTTP 代理           |

`client -h`、`server -h`、`check -h` 查看对应帮助。

| 参数              | 默认值              | 说明                                       |
| --------------- | ---------------- | ---------------------------------------- |
| `-bucket`       | 必填               | 包含桶域名的完整 HTTP/HTTPS URL，可带路径前缀           |
| `-uuid`         | `OSSTUNNEL_UUID` | 必须为 UUID v4，两端一致，每对实例使用不同值               |
| `-front`        | 空                | 前置域名及可选端口，控制 TLS SNI 和默认连接地址             |
| `-connect`      | 空                | 仅覆盖 TCP 连接地址，格式为 `host:port`             |
| `-listen`       | `127.0.0.1:8080` | 本地代理地址，仅 client 使用                       |
| `-parallel`     | `4`              | 每方向并行批次数，范围 1–32，仅 client 配置             |
| `-batch-size`   | `262144`         | 批次上限，单位字节，范围 32781–4194304，仅 client 配置   |
| `-poll`         | `20ms`           | 最小轮询间隔，范围 1ms–1s，两端可独立设置                 |
| `-flush`        | `10ms`           | 非满批次刷新间隔，大于 0 且不超过 1s，仅 client/server 使用 |
| `-peer-timeout` | `60s`            | 无入站批次时断开会话的超时，至少 15s                     |

底层对象请求每次最多等待 10 秒。网络错误、408、429 和 5xx 最多尝试 4 次，永久错误立即返回。

## 实测性能与费用

本次实测已验证桶的匿名 **PUT、GET、HEAD、DELETE** 权限，启动 server 和 client 后握手成功，并完成下载与上传测试。两端均运行在同一台沙箱机器上，使用 OSS 新加坡节点；目标站点为 `speed.cloudflare.com`，单连接直连基线约为 **67 MB/s 下载 / 76 MB/s 上传**。

| 参数（由 client 配置） | 下载 | 上传 |
| --- | --- | --- |
| 默认：`parallel=4`，`batch=256 KiB` | 5.0–6.5 MB/s | 4.5 MB/s |
| `parallel=16`，`batch=1 MiB` | **50.6 MB/s** | 39 MB/s |
| 最大参数：`parallel=32`，`batch=4 MiB` | **74.5 MB/s（约 600 Mbps）** | **56 MB/s（约 450 Mbps）** |

默认参数下，10MB 下载约为 5.0 MB/s，大文件稳态约为 6.5 MB/s；上传方向也进行了稳态测试，其中包括 50MB 上传。表中批次大小分别对应 `-batch-size 262144`、`1048576`、`4194304` 字节。

- **大文件吞吐对参数很敏感。** 本次默认参数的吞吐约为最大参数的 1/12，主要瓶颈在等待 ACK 确认的轮询往返节奏；增加批次大小和并发数可显著提高吞吐。
- 最大参数下，本次下载速度超过了单连接直连基线。OSS 段并发传输批次可更充分地利用出口带宽；`parallel=32` 表示每方向最多 32 个在途批次。
- **小请求仍有明显延迟。** 1KB 请求的端到端延迟约为 **0.26–0.39 秒**，包含 CONNECT 握手和轮询等待。浏览网页可能感觉明显卡顿，大文件传输更适合这组高吞吐参数。

传输大文件时，可在 client 命令上添加以下参数；它们会在握手时传给 server：

```sh
./bin/osstunnel client \
  -bucket https://YOUR-BUCKET.oss-ap-southeast-1.aliyuncs.com \
  -uuid YOUR-UUID \
  -parallel 32 -batch-size 4194304
```

### 费用估算

沿用此前费用分析的计价假设，最大参数下传输 **100MB 仍约需 0.05 元人民币**，费用主要由流量产生。按满批次约 4MB 估算，100MB 数据约需 **25 次数据 PUT**，相比默认批次约 400 次少一个数量级；该数字不包含 ACK、轮询、删除等请求，实际数据 PUT 数还会受帧开销和提前刷新影响。

在本次测试环境和计价假设下，大参数使下载速度提高约 12 倍，同时减少每单位数据的写入请求，是大文件传输的推荐配置。0.05 元是估算，并非本次实测账单；实际费用取决于桶所在区域、流量方向及 OSS 计价。

### 测试环境与清理

真实部署中 client 和 server 通常位于不同机器，端到端延迟会包含两端各自到 OSS 新加坡节点的网络 RTT，吞吐可能低于本次同机实测。测试对象均已由隧道自动删除，进程已停止，临时文件已清理，避免空转轮询继续产生请求费。

## 域前置

使用 HTTPS 桶地址时支持把 HTTP Host、TLS SNI 和 TCP 连接地址分开：

| 配置                                                         | 控制内容                                |
| ---------------------------------------------------------- | ----------------------------------- |
| `-bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com` | 对象路径与 HTTP Host                     |
| `-front FRONT-HOST`                                        | TLS SNI，默认也连接这个域名的 443 端口           |
| `-front FRONT-HOST:PORT`                                   | SNI 仍为域名，TCP 使用指定端口                 |
| `-connect ENTRY-HOST:443`                                  | 可选，仅覆盖 TCP 地址；也可填写 IP 或 `[IPv6]:端口` |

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

检查成功后，在相应机器的 `client` 或 `server` 命令上附加同样参数。两端可以选择不同连接路径，例如 server 使用桶的内网地址，client 使用公开入口。TLS 证书始终按 SNI 域名验证，不提供跳过校验的开关；HTTP Host 始终保留桶地址。
