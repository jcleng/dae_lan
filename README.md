# dae_lan

<img src="dae_lan/screenshot-webui.png" border="0" width="90%">

**只代理 docker 网卡，每个网卡走各自选定的节点。** 其余流量（宿主机、`eth0`、`wlan0`、未选中的 docker 网卡）完全不经过代理。

基于 [daeuniverse/dae](https://github.com/daeuniverse/dae) 的 eBPF 数据面，并在其上增加「网卡 → 节点」绑定层与 Web UI。

<p align="left">
  <a href="https://github.com/jcleng/dae_lan/releases"><img src="https://img.shields.io/github/v/release/jcleng/dae_lan?logo=rocket" alt="version"></a>
  <img src="https://img.shields.io/badge/license-AGPL--3.0-orange" alt="License">
  <img src="https://img.shields.io/badge/platform-linux%20%7C%20amd64%20%7C%20arm64%20%7C%20armv7-blue" alt="platform">
</p>

## 下载

从 [Releases](https://github.com/jcleng/dae_lan/releases) 获取对应架构的二进制（静态链接，无需 glibc）：

```bash
chmod +x dae-lan_v0.x.y_linux_amd64
sudo ./dae-lan_v0.x.y_linux_amd64 -c /etc/dae-lan/config.dae
# Web UI: http://<host>:8090
```

支持 `linux/amd64`、`linux/arm64`、`linux/armv7`。

## 它解决什么问题

dae 本身只能：

```dae
global { lan_interface: br-1a99ccdb6959,br-6409eb79133b }
group  { my_group { filter: ... } }
routing { default -> my_group }
```

即所有 LAN 网卡**共用同一套**路由规则，无法让 `br-1a99ccdb6959` 走香港节点、`br-6409eb79133b` 走美国节点。

dae_lan 的配置只表达两件事：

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

1. 读取每个绑定网卡的实际子网（docker bridge 一定带独立网段，如 `172.20.0.0/16`）；
2. 为每个被引用的节点生成独占 group（`filter: subtag(regex: ^<tag>$)`）；
3. 生成源地址规则：

   ```dae
   sip(172.20.0.0/16)    -> dae_lan_hk1
   sip(192.168.48.0/20)  -> dae_lan_us1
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

> **DNS 的两个坑**：上游不能写 `127.0.0.1`（dae 在独立 netns 里解析，那里没有你的 loopback DNS）；Google 域名需通过 `proxy` 块走代理解析，否则国内解析器返回污染结果，Google Play 会登录失败。默认值已处理这两点。

完整示例见 [`dae_lan/config.example.dae`](dae_lan/config.example.dae)，更多说明见 [`dae_lan/README.md`](dae_lan/README.md)。

## Web UI

![Web UI](dae_lan/screenshot-webui.png)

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

## 运行要求

需要 root 及 `CAP_BPF` / `CAP_NET_ADMIN` / `CAP_SYS_RESOURCE`（eBPF + netns + TC hook）。内核需支持 `BPF_F_ADJ_ROOM_*` 与 cgroup2。

## 从源码构建

```bash
go build -o dae-lan ./dae_lan/cmd/dae-lan
./dae-lan -v
```

需要 **Go 1.27+**。`control/` 下的 bpf2go 产物（`.go` 与 `//go:embed` 嵌入的 `.o`）**已随仓库提交**，因此克隆后无需 `clang`、也无需初始化子模块。

仅在改动 `control/kern/*.c` 时才需要 `clang`、`llvm-strip` 与子模块头文件，详见 [`dae_lan/README.md`](dae_lan/README.md#构建)。

## 发布

推送 `v*` tag 即可自动构建三平台二进制并发布到 Releases：

```bash
git tag v0.1.0 && git push origin v0.1.0
```

也可在 Actions 页面手动触发 `Release` workflow 并指定版本号。

## 测试

```bash
go test ./dae_lan/...
```

覆盖：配置严格校验、多网卡多节点映射、未绑定网卡绝不被代理、UI 覆盖与持久化、Web API 与鉴权、dae 配置默认值与 group/节点注入契约。

## 许可

沿用上游 dae 的 [AGPL-3.0](LICENSE)。
