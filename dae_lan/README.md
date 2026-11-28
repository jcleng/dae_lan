# dae_lan

只代理 **docker 网卡（`lan_interface`）** 的 dae：为每个网卡**单独指定节点**，其余流量（宿主机、eth0、wlan0、未选中的 docker 网卡）完全不经过代理。

基于 [daeuniverse/dae](https://github.com/daeuniverse/dae) 的 eBPF 数据面（上游 `main`，`0d85246`），dae_lan 只在其上加了一层「网卡 → 节点」的绑定层与 Web UI。

## 它解决什么问题

dae 本身只能：

```dae
global { lan_interface: br-1a99ccdb6959,br-6409eb79133b }
group  { my_group { filter: ... } }
routing { default -> my_group }
```

即所有 LAN 网卡共用**同一套**路由规则，无法让 `br-1a99ccdb6959` 走香港节点、`br-6409eb79133b` 走美国节点。

dae_lan 的配置只表达这两件事：

```dae
node {
    hk1: 'ss://...'
    us1: 'vmess://...'
}
bind {
    br-1a99ccdb6959: hk1
    br-6409eb79133b: us1
}
```

## 工作原理

dae 的 routing matcher 按**连接**匹配，没有 ingress-interface 条件。dae_lan 的做法是：

1. 读取每个绑定网卡的实际子网（docker bridge 一定带有独立网段，如 `172.20.0.0/16`）；
2. 为每个被引用的节点生成一个独占 group（`filter: name(keyword: <节点名>)`）；
3. 生成源地址规则：

   ```dae
   sip(172.20.0.0/16) -> dae_lan_hk1
   sip(192.168.48.0/20) -> dae_lan_us1
   fallback: direct
   ```

因此：

- **只有**绑定网卡所在网段的流量被代理；
- 其他所有流量走 `direct`，从未被劫持到代理；
- 未声明的 `br-*` 网卡既不进 `lan_interface`，也不产生规则；
- 被 `bind` 引用的节点以外的节点不会被拨号（不浪费健康检查）。

`fe80::/64` 链路本地地址会被过滤：所有网卡共享该地址，若作为 `sip()` 规则会让不同网卡串流到错误节点。

## 配置

仅支持 5 个 section：`global` / `node` / `bind` / `dns` / `api`。其余（`subscription` / `group` / `routing`）在解析阶段直接报错，避免"写了却无效"。

```dae
global {
    tproxy_port: 12345                # eBPF 数据面内部端口，非 HTTP/SOCKS
    log_level: info                   # error|warn|info|debug|trace
    wan_interface: auto
    auto_config_kernel_parameter: true
    #sniffing_timeout: 30ms
}

node {
    hk1: 'ss://...'
    us1: 'hysteria2://password@host:443/?sni=example.com'
}

bind {
    br-1a99ccdb6959: hk1
    br-6409eb79133b: us1
    #br-*: hk1                        # 通配符：所有 br- 网卡都走 hk1
}

dns {
    upstream {
        alidns: 'tcp+udp://223.5.5.5:53'
        googledns: 'tcp+udp://8.8.8.8:53'
    }
    fallback: alidns
    proxy {                            # 这些域名走代理节点解析
        google.com
        googleapis.com
        gstatic.com
    }
}

api {
    listen: '0.0.0.0:8090'
    #secret: 'change-me'
}
```

### 关于 DNS

`dns` 段可省略，省略时使用与上方相同的默认值。

两个容易踩的坑：

1. **上游不能用 `127.0.0.1`**。dae 在自己的 netns 里解析 DNS，那里没有 dnsmasq/v2raya 的 loopback 监听，所有查询都会 `SERVFAIL`。
2. **`proxy` 块决定哪些域名走代理解析**。国内解析器对 Google 域名返回被污染的结果，这正是 Google Play 登录报「与 Google 服务器通信时出现问题」的原因。默认已包含 Google 相关域名；自己写 `proxy` 块会**完全替换**默认值。

完整示例见 [`dae_lan/config.example.dae`](dae_lan/config.example.dae)。

## Web UI

```bash
dae-lan -c /etc/dae-lan/config.dae
# 打开 http://<host>:8090
```

- 列出所有 docker 网卡及其子网、当前节点、状态（代理中 / 等待网卡 / 未绑定）；
- 下拉框切换节点，**立即热重载**，无需重启；
- 选择不会改写 `config.dae`，而是写入同目录 `overrides.json`（UI 覆盖优先于文件）；
- 配置了 `secret` 时，用 `?secret=...` 访问一次即可。

```bash
curl 'http://127.0.0.1:8090/api/status'
curl -XPOST 'http://127.0.0.1:8090/api/bind' \
     -H 'Content-Type: application/json' \
     -d '{"interface":"br-1a99ccdb6959","node":"us1"}'
```

## 构建

只需 **Go 1.27+**：

```bash
go build -o dae-lan ./dae_lan/cmd/dae-lan
./dae-lan -v
```

`control/` 下的 bpf2go 产物（`bpf_bpfel.go`、`bpf_bpfel.o` 等 4 组）**已随仓库提交**，因此克隆后无需 `clang`、也无需初始化子模块即可直接构建。

> 这些 `.o` 是编译后的 eBPF 字节码，被生成代码以 `//go:embed` 嵌入二进制。Windows/macOS 上构建 Linux 目标时请显式指定：
> ```bash
> GOOS=linux GOARCH=amd64 go build -o dae-lan ./dae_lan/cmd/dae-lan
> ```

### 修改 eBPF 源码后重新生成

仅在改动 `control/kern/tproxy.c` 等 C 源码时才需要，要求 `clang`、`llvm-strip` 与子模块头文件：

```bash
git submodule update --init --depth 1

export BPF_CLANG=clang
export BPF_STRIP_FLAG=-no-strip
export BPF_TARGET=bpfel,bpfeb
export BPF_CFLAGS="-O2 -Wall -Wno-unused-variable -Wno-unused-function -Wno-address-of-packed-member -Wno-compare-distinct-pointer-types"
go generate ./control/control.go
```

## 运行要求

## 运行要求

需要 root 及 `CAP_BPF` / `CAP_NET_ADMIN` / `CAP_SYS_RESOURCE`（eBPF + netns + TC hook）：

```bash
sudo ./dae-lan -c /etc/dae-lan/config.dae
```

内核需支持 `BPF_F_ADJ_ROOM_*` 与 cgroup2（dae 上游要求）。无相关 capability 的容器内会报
`rlimit.RemoveMemlock: failed to set memlock rlimit: operation not permitted`。

## 目录

```
dae_lan/
├── cmd/dae-lan/main.go            # 命令行入口
├── internal/config/               # config.dae 解析（仅 node/bind/global/api）
├── internal/iface/                # 网卡发现与子网解析
├── internal/engine/               # Config → dae 配置转换、控制平面生命周期
├── internal/daemon/               # 配置合并、热重载、UI 覆盖持久化
├── internal/web/                  # HTTP API + 内嵌 UI
└── config.example.dae
```

上游 dae 代码（`control/`、`component/`、`config/` 等）保持原样，便于跟进上游；dae_lan 的全部逻辑在 `dae_lan/` 目录内。

## 测试

```bash
go test ./dae_lan/...
```

覆盖：配置严格校验、多网卡多节点映射、未绑定网卡绝不被代理、UI 覆盖与持久化、Web API 与鉴权。

## 许可

沿用上游 dae 的 AGPL-3.0。
