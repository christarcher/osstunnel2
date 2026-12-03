# OSSTunnel2

[中文](README.md) | [English](README_EN.md)

A TCP tunnel written in Go that relays traffic through an object storage bucket. Supports plain HTTP proxying and HTTPS CONNECT.

## Features

- Configure both ends with a shared UUID v4; encryption keys and channel prefixes are derived automatically.
- Uses anonymous PUT, HEAD, GET, and DELETE. No access keys, vendor SDKs, or LIST permission are required.
- Encrypts data, handshakes, and acknowledgements with AES-256-GCM. Object keys are included in authentication.
- Supports domain fronting with independently configurable HTTP Host, TLS SNI, and TCP connection addresses.
- Uses concurrent batches in both directions, cumulative acknowledgements, connection reuse, and bounded buffers. Supports TCP half-close.

## How it works

```mermaid
graph LR
    A["Browser / curl"] -->|"HTTP proxy / CONNECT"| B["client: local listener"]
    B <-->|"Encrypted objects: PUT / HEAD / GET / DELETE"| C["Anonymous object storage bucket"]
    C <-->|"Encrypted objects: PUT / HEAD / GET / DELETE"| D["server: TCP exit"]
    D <-->|"TCP; DNS resolved remotely"| E["Destination website"]
```

## Automated builds and downloads

[GitHub Actions](https://github.com/christarcher/osstunnel2/actions/workflows/build.yml) runs on every push, pull request, or manual trigger. It uses the latest stable Go release, runs tests with race detection and `go vet`, and cross-compiles these three binaries:

| Platform | Binary |
| --- | --- |
| Linux arm64 | `osstunnel-linux-arm64` |
| Linux amd64 (x86-64) | `osstunnel-linux-amd64` |
| Windows x86-64 (called amd64 in Go) | `osstunnel-windows-amd64.exe` |

Open a successful workflow run and download **osstunnel-binaries** from the **Artifacts** section at the bottom of the page. The archive contains the three binaries and a `SHA256SUMS` checksum file. Artifacts are retained for 30 days. After extracting on Linux, run `chmod +x osstunnel-linux-<architecture>` before launching the binary.

The workflow is defined in [.github/workflows/build.yml](.github/workflows/build.yml). No Secrets need to be configured. To start a build manually, open the Actions page above and click **Run workflow**.

## Running

Go 1.22 or newer is required to build from source. Prebuilt binaries do not require Go to be installed. Both ends must be able to access the same bucket with anonymous **PUT, GET, HEAD, and DELETE** permissions. LIST, COPY, access keys, and vendor SDKs are unnecessary. Use a direct bucket endpoint that promptly serves newly written objects; avoid CDNs that cache stale objects or 404 responses.

| Command | Purpose |
| --- | --- |
| `keygen` | Generate a random UUID v4; takes no arguments |
| `check` | Check anonymous permissions, encrypted reads/writes, and the selected connection route; clean up test objects |
| `server` | Wait for a handshake and connect to destinations as the TCP exit |
| `client` | Complete the handshake and start a local HTTP proxy |

Use `client -h`, `server -h`, or `check -h` for command help.

### Quick start

The following examples assume a Linux amd64 binary downloaded from Actions. For Linux arm64, use `./osstunnel-linux-arm64`; on Windows, use `.\osstunnel-windows-amd64.exe` with the same command arguments.

Generate one UUID and configure both ends with that same value:

```sh
chmod +x osstunnel-linux-amd64
./osstunnel-linux-amd64 keygen
```

Replace `YOUR-UUID` with the generated UUID and replace the example bucket URL with your actual bucket endpoint. Check bucket access on each machine:

```sh
./osstunnel-linux-amd64 check \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
  -uuid YOUR-UUID
```

Start the exit server:

```sh
./osstunnel-linux-amd64 server \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
  -uuid YOUR-UUID
```

Then start the client on your local machine:

```sh
./osstunnel-linux-amd64 client \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
  -uuid YOUR-UUID \
  -listen 127.0.0.1:8080
```

Configure your browser to use the HTTP proxy at `127.0.0.1:8080`, or test it with curl:

```sh
curl --proxy http://127.0.0.1:8080 https://example.com
```

### Options

| Option | Default | Description |
| --- | --- | --- |
| `-bucket` | Required | Full HTTP/HTTPS bucket URL; may include a path prefix |
| `-uuid` | `OSSTUNNEL_UUID` | Shared UUID v4; must match on both ends; use a different value for each pair |
| `-front` | Empty | Front hostname and optional port; controls TLS SNI and the default TCP destination |
| `-connect` | Empty | Override only the TCP destination; use `host:port` |
| `-listen` | `127.0.0.1:8080` | Local proxy address; client only |
| `-parallel` | `4` | Concurrent batches per direction, from 1 to 32; configured by the client |
| `-batch-size` | `262144` | Maximum batch size in bytes, from 32781 to 4194304; configured by the client |
| `-poll` | `20ms` | Minimum polling interval, from 1ms to 1s; set independently on each end |
| `-flush` | `10ms` | Flush interval for partially filled batches; greater than 0 and at most 1s; client/server only |
| `-peer-timeout` | `60s` | Disconnect after receiving no incoming batches for this duration; at least 15s |

Each underlying object request has a 10-second timeout. Network errors and HTTP 408, 429, and 5xx responses allow up to four attempts. Permanent errors fail immediately.

Each UUID identifies one client/server pair, supporting up to 128 simultaneous TCP connections. Generate a separate UUID for each pair. UUID format validation cannot prevent reuse: multiple clients using the same UUID will conflict. After a connection fails, the client exits; restart it to create a new session. The server waits for another client after the previous session times out. Connection resumption, UDP, SOCKS, and background management are not implemented.

## Domain fronting

With an HTTPS bucket endpoint, HTTP Host, TLS SNI, and the TCP connection address can be set independently:

| Setting | Controls |
| --- | --- |
| `-bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com` | Object path and HTTP Host |
| `-front FRONT-HOST` | TLS SNI; also connects to this hostname on port 443 by default |
| `-front FRONT-HOST:PORT` | TLS SNI remains the hostname; TCP uses the specified port |
| `-connect ENTRY-HOST:443` | Optional TCP address override; accepts an IP address or `[IPv6]:port` |

Replace `FRONT-HOST` and `ENTRY-HOST` with actual working endpoints:

```sh
./osstunnel-linux-amd64 check \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
  -uuid YOUR-UUID \
  -front FRONT-HOST

# Connect to ENTRY-HOST, use FRONT-HOST for TLS SNI, and keep the bucket HTTP Host.
./osstunnel-linux-amd64 check \
  -bucket https://YOUR-BUCKET.oss-cn-hangzhou.aliyuncs.com \
  -uuid YOUR-UUID \
  -front FRONT-HOST -connect ENTRY-HOST:443
```

After a successful check, add the same routing options to the corresponding `client` or `server` command. The two ends can use different routes, such as an internal bucket endpoint on the server and a public endpoint on the client. TLS certificates are always verified against the SNI hostname; there is no option to skip verification. HTTP Host always uses the bucket endpoint.

## Building from source

Build the same three targets as Actions, with outputs in `bin/`:

```sh
sh scripts/build.sh linux/arm64 linux/amd64 windows/amd64
```

With no arguments, the script builds all six supported targets: Linux, Windows, and macOS, each for amd64 and arm64:

```sh
sh scripts/build.sh
```

The script uses `CGO_ENABLED=0`, so the resulting binaries can be copied directly to their target machines without additional runtime dependencies. Cross-compilation does not verify native execution on each target platform.

Run tests and static checks:

```sh
go test -race ./...
go vet ./...
```

See [DEV.md](DEV.md) (Chinese) for protocol details, encryption and object layout, throughput tuning, benchmarks, and the source code structure.
