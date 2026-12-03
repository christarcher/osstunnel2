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
