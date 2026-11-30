# 便宜 VPS 当公网网关（隐藏源站 IP），以及分布式 Postgres 与多机应用层

日期：2026-11-30。语言：中文。相关：ADR 0003、0004、0005、0017、0018、0019、0021、0023，
`docs/research/2026-11-27-stateful-ha-kamal-uncloud.md`，`docs/site/mesh.md`、`roles.md`、
`cloudflare-tunnel.md`、`high-availability.md`、`postgres-replication.md`。

标注“未核实”的内容来自搜索摘要，没有打开原文确认。

## 问题

1. “我们有一台便宜的 VPS，想让它当公网网关（反向代理），后面的应用 Server 的 IP 不暴露。怎么做？有现成方案吗？比如 Uncloud。”
2. 分布式 Postgres，以及 Node.js / Rails 多机部署加负载均衡（像 Kamal、Uncloud 那样），Yoho 应该怎么做。

## 一、VPS 边缘网关：现成方案

| 方案 | 结构与 TLS 终止位置 | 客户端真实 IP | 健康检查 / 故障切换 | 许可证；源站要跑什么 |
| --- | --- | --- | --- | --- |
| **Pangolin**（fosrl/pangolin） | VPS 上：Pangolin 控制面 + Traefik（TLS）+ Gerbil（WireGuard、SNI 代理）；源站 Newt 主动外连。HTTPS 资源在边缘终止 TLS，raw TCP 资源可以端到端 TLS | HTTPS 资源走 X-Forwarded-For（未核实）；TCP 透传要 PROXY protocol | 有健康检查和多 site 负载均衡 | AGPL-3 社区版 + 商业版；源站跑 Newt。<https://github.com/fosrl/pangolin>，<https://docs.pangolin.net/manage/sites/understanding-sites> |
| **frp** | frps（VPS）+ frpc（源站）；HTTPS 类型在边缘终止，TCP 类型透传 | HTTP 默认带 X-Forwarded-For；TCP/UDP 支持 PROXY protocol | 未核实 | Apache-2.0；源站跑 frpc。<https://gofrp.org/en/docs/features/common/realip/> |
| **rathole** | Rust TCP/UDP 隧道，TLS 透传；默认传输不加密，需配 Noise/TLS | 未核实 | 未核实 | Apache-2.0；源站跑客户端 |
| **inlets** | TCP 模式透传，TLS 在源站终止 | 未核实 | 未核实 | pro 版闭源收费，不适合开源项目 |
| **boringproxy** | 服务端终止 TLS | 未核实 | 未核实 | MIT，2023-01 后无发布，基本停更 |
| **Tailscale Funnel** | 中继按 SNI 转 TCP，源站 tailscaled 终止 TLS；只有 443/8443/10000 端口，带宽受限 | 未核实 | 无 | 闭源服务，不是“自己的 VPS”。<https://tailscale.com/docs/features/tailscale-funnel> |
| **Cloudflare Tunnel** | cloudflared 外连，Cloudflare 终止 TLS | 头部 | 多 connector（最多 25 个）互为备份；cloudflared 不重试失败请求（ADR 0004） | 专有服务。**Yoho 已支持** |
| **NetBird 反向代理**（v0.65+） | 代理集群 + mesh，支持 L4 TLS 透传；自托管要 NetBird proxy + Traefik | 未核实 | 未核实 | 每台源站跑 agent。<https://netbird.io/knowledge-hub/tailscale-vs-netbird> |
| **WireGuard + Caddy / HAProxy / nginx stream（自己搭）** | 边缘终止 TLS；或用 caddy-l4 做 SNI 透传，向上游发 PROXY protocol v1/v2 | X-Forwarded-For 或 PROXY protocol | 自己配上游健康检查 | 全开源；源站只要内核 WireGuard。<https://github.com/mholt/caddy-l4/blob/master/docs/handlers/proxy.md> |

### Uncloud

- Caddy 默认以 global service 跑在每台机器上（80/443/443udp）；`uc machine init --no-caddy` 可以跳过。证书和 ACME challenge 存在集群共享存储，所以多台机器都能签证书。<https://uncloud.run/docs/concepts/ingress/overview>
- `uc caddy deploy --machine m1` 可以只在部分机器部署 Caddy，`x-machines` 限定服务放在哪（来自搜索摘要）。<https://uncloud.run/docs/concepts/ingress/managing-caddy/>
- 服务之间通过 WireGuard mesh 按名字互访。“一台 Caddy 通过 mesh 代理别的机器上的容器”文档没有直接写，但从设计看应该可行（未核实）。
- 所以在 Uncloud 里“只有一台机器公网入口”也要手工组合，没有现成的“edge”概念。

### Kamal / kamal-proxy

- Kamal 每台主机只给本机 kamal-proxy 传一个 `--target`，`deploy.yml` 里没有多目标负载均衡的配置项。<https://github.com/basecamp/kamal-proxy/discussions/142>
- kamal-proxy 本身可以重复 `--target` 做轮询，据称 2025-04 由 PR #124 加入，但 README 没写（来源 <https://github.com/basecamp/kamal-proxy/issues/15>，未核实）。
- 37signals 的做法是把 `basecamp/kamal-proxy:lb` 当 accessory 跑成负载均衡器，证书放 NFS 共享卷；维护者希望下个大版本把它整合进 `deploy.yml`。<https://github.com/basecamp/kamal-proxy/discussions/180>
- 维护者建议：多主机时在负载均衡器终止 TLS，向应用主机发普通 HTTP（discussion #142）。
- 上游 kamal-proxy 没有 PROXY protocol 支持（只有第三方 fork 有）。

### 隐藏源站 IP 的坑

来源：<https://openpanel.com/blog/cloudflare-origin-ip-leak/>，<https://stackharbor.com/en/knowledge-base/cffix-origin-ip-exposed/>

- **DNS 历史记录永久可查。** 源站 IP 曾经公开过，就换一个新 IP。
- **出站流量暴露 IP。** 发邮件、webhook、pingback、抓取远程图片都会暴露。邮件走中继（SES/Postmark 等）；需要时让出站也走边缘。
- **ACME。** 源站不对外，HTTP-01 签不了证书。要么在边缘签，要么用 DNS-01（Yoho 目前没有 DNS-01）。
- **防火墙。** 源站 80/443 只允许边缘或 mesh 访问，IPv4 和 IPv6 都要关。只关 IPv4 的话，公网 IPv6 仍然可达。
- **Docker 发布的端口绕过 UFW。** Yoho 已经在 Connections 上用 `mangle PREROUTING` 解决了这个问题（roles.md）。
- **SSH 端口。** 放到 mesh / tailnet 上，或者只允许自己的 IP。
- **其他泄露。** 灰云 DNS 记录、MX、证书透明度日志也会泄露。
- **边缘是单点。** 可以加第二台边缘，用多条 A 记录或带健康检查的 DNS 故障切换，或者用云厂商浮动 IP。便宜 VPS 做不了 anycast。Yoho 的 mesh 也没有 hub 故障切换。
- **带宽与 DDoS。** 所有请求和响应都经过边缘，消耗它的流量额度。便宜 VPS 扛不住大流量 DDoS，需要时在边缘前面再加 Cloudflare。

### 给 Yoho 的建议：Edge Server

结构：一台 Server 标记为 edge。它是 mesh hub，只跑代理，是唯一开放公网 80/443 的机器。应用 Server 用 `endpoint: none` 或者关掉公网 80/443，入口只剩 mesh。

**已有：**

- WireGuard mesh，带 hub 和外连的 `endpoint: none` Server（ADR 0018）。
- 每台 Server 一个 kamal-proxy，健康门控切换（ADR 0004）。
- Roles 放置与 Connection。Connection 端口只发布在 mesh 地址，并有 Yoho 自有的 `mangle PREROUTING` 防火墙（ADR 0017/0019）。
- Cloudflare Tunnel 多 connector（#88）。
- tsnet Gate 已经引入 Tailscale 依赖（ADR 0023），可以作为 mesh 之外的另一种私网 / SSH 通道。

**缺：**

1. **Edge 的声明方式。** 例如 `servers.<name>.edge: true`，或一个只放 Proxy 的 Role。不在 edge 上放任何 App Service，只放 Proxy。
2. **边缘代理以 mesh IP 为上游。**
   - **方案 A（推荐先做）：** edge 上的 kamal-proxy 用多个 `--target meshIP:port`，轮询，带 `/up` 健康检查。复用已有的镜像固定和部署逻辑。
   - **方案 B：** edge 上跑 Caddy（ACME、负载均衡、健康检查；加 caddy-l4 才有 SNI 透传和 PROXY protocol）。需要新增一套代理，暂不做。
   - TLS 在 edge 终止，客户端 IP 通过 X-Forwarded-For 传给应用。
3. **应用 Server 上的 HTTP 端口只对 edge 的 mesh IP 开放。** 复用 Connection 的 `mangle PREROUTING` 过滤，IPv4 和 IPv6 都要处理。公网 80/443 不监听，或者被丢弃。
4. **跨主机部署顺序。** 新容器在应用 Server 上健康后，再更新 edge 的 target 列表；旧 target 先 drain 再移除。否则单机 kamal-proxy 的零停机在 edge 后面就失效了。
5. **ACME 只在 edge 做。** 现在“同一 hostname 多台 Server 各自 HTTP-01”会被拒绝（#88），edge 是第一方的替代方案。
6. **`yoho doctor` / `config check` 加泄露检查。** 应用 Server 的公网 IPv4/IPv6 80/443 是否仍然可达；DNS A/AAAA 记录是否指向应用 Server 而不是 edge；SSH 是否在公网开放（只给提示）。
7. **SSH 走私网（可选）。** `yoho mesh up` 之后，可以选择通过 mesh 或 tailnet 访问应用 Server，再关掉公网 SSH。首次 setup 仍需公网 SSH，这一步必须 opt-in，并且要先验证私网 SSH 能连上，再关公网，防止把自己锁在外面。
8. **第二台 edge（后续）。** `edge` 允许多台；mesh 目前只有一个 hub，需要先设计 hub 冗余，见 ADR 0018。

**不做：** 自研隧道协议、Pangolin 式控制面（违反 ADR 0003）。想要“零自建”的用户继续用 Cloudflare Tunnel，它已经能隐藏源站 IP。

## 二、分布式 Postgres

| 方案 | 自动 failover | 常驻进程 | 最少节点 | Compose 镜像 | 许可证 | 成熟度 |
| --- | --- | --- | --- | --- | --- | --- |
| Patroni + etcd | 是 | Patroni + DCS | 3 个 etcd + 2 个 PG（etcd 可与 PG 同机，加 1 个见证节点） | Spilo；Patroni 仓库自带 3 etcd + 3 PG + HAProxy 的 compose 示例 | MIT / Apache-2.0 | 最成熟（4.1.5，2026-08） |
| repmgr | 是（repmgrd） | 是 | 3（建议加见证节点） | 无官方镜像 | GPL（未核实） | 5.5.1，2026-11 |
| pg_auto_failover | 是（monitor） | 是 | 3 | 社区镜像 | PostgreSQL License（未核实） | monitor 是单点，维护状态未核实 |
| Stolon | 是 | 是 | 3+ | 社区镜像 | Apache-2.0（未核实） | 疑似停更（未核实） |
| CloudNativePG | 是 | operator | — | 只支持 k8s | Apache-2.0 | 不适用 |
| pgEdge Spock | 多主逻辑复制，不选主 | 扩展 | 2+ | 有 | 2025-09 起 PostgreSQL License | 较新；“免费只限开发测试”的说法未核实 |
| Citus | 分片，不解决 HA | 扩展 | — | 有 | 开源 | 解决的是另一个问题 |
| YugabyteDB / CockroachDB | Raft | 是 | 3 | 有 | Cockroach 自托管要 license key | 不是原生 PG，不适合 2–5 台便宜机器 |
| Multigres（Supabase） | 是 | 是 | 3 | v0.1 alpha | 开源 | alpha |

来源：<https://github.com/patroni/patroni/blob/master/docker-compose.yml>，<https://github.com/zalando/spilo>，<https://www.pgedge.com/blog/pgedge-goes-open-source>，<https://supabase.com/changelog/multigres-private-alpha>，<https://daily.dev/posts/cockroachdb-updates-licensing-model-with-free-enterprise-version-for-smaller-companies-zmgav4bbn>

**连接池和路由：**

- PgBouncer 不做读写分离，也不做故障切换。
- PgCat 支持读负载均衡。
- PgDog 能感知主从切换并改写写入目标（<https://github.com/pgdogdev/pgdog>）。
- 标准组合是 HAProxy 检查 Patroni REST 的 `/primary` 和 `/replica`。

**SQLite 系：**

- Litestream 活跃，适合当备份手段。
- LiteFS 进入维护模式。
- Rails/PG 应用不适用。

**Kamal 和 Uncloud 用户怎么做：**

- Kamal 只有社区的主从 accessory 文章，没有 promote 步骤（2026-11-27 报告已覆盖）。
- Uncloud 的 volume 是单机的。路线图写了“volume 快照、增量备份、复制”和自托管数据库（<https://psviderski.substack.com/p/a-year-of-building-uncloud>），所以 Uncloud 2026 年内可能会做 volume 复制。
- Yoho 的差异点应该是“诚实、有 CI 测试的方案”，而不是承诺 HA。

### 给 Yoho 的建议

已有：PG 和 MariaDB 主从方案（手动、带 fencing 的 `yoho db promote`）、`instances: true` 实例 Connection、mesh 防火墙、Backup drill。

1. **连接池 + 只读副本 Connection 方案。** 在现有 standby 示例上加 PgBouncer（或 PgDog），作为每台应用 Server 上的无状态 Service。再加一个指向 standby 的 replica Connection，让 Rails `database.yml` 的 `primary_replica` 和 Node 的读连接能用上。文档写清连接数的计算：主机数 × 进程数 × 池大小。
2. **Patroni 方案（opt-in，3 台 Server），明确是“用户运行的 HA 软件”，不是 Yoho 做 HA。**
   - 每个 Patroni/Spilo 节点都是固定在自己 Server 上的 Stateful Service，每个 volume 仍然只属于一台 Server，所以 ADR 0005 不用改。
   - etcd 每台一个。应用 Server 上跑 HAProxy 检查 `/primary`，Connection 指向 HAProxy。
   - ADR 0003 只约束 Yoho 自己不常驻，用户 Service 里跑 Patroni 不违反它。但需要一个新 ADR 写明：
     - deploy 不能同时重启全部 etcd/Patroni 成员，要逐台滚动，先 replica 后 leader，等每台 `/health` 通过再继续。
     - Backup 从 leader 或 replica 取，取哪个要写明。
     - `yoho db promote` 与 Patroni 互斥。
     - 镜像固定 digest。
   - 只有 2 台 Server 时继续用手动 `db promote` 方案。
3. **明确不推荐：** Citus、Yugabyte、CockroachDB（许可证）、Stolon（维护）、Multigres 和 pgEdge（太新）。

## 三、多机应用层：Rails / Node.js 加负载均衡

单机应用变多机时会坏的地方：

| 问题 | 解决 |
| --- | --- |
| 本地上传文件（Active Storage `:local`、写容器卷） | 对象存储（S3/R2） |
| 内存或磁盘缓存（Next.js 默认缓存，`revalidateTag` 只清本实例） | 共享缓存：Redis 或 Solid Cache；Next.js 配 `cacheHandler` 并设 `cacheMaxMemorySize: 0`（<https://nextjs.org/docs/app/guides/self-hosting>） |
| 定时任务在每台主机各跑一次（Solid Queue recurring、node-cron） | 只放在一个 Role 上跑 |
| migration 跑 N 次 | 每次部署只跑一次（Yoho release command） |
| WebSocket 亲和性（Socket.IO） | Redis adapter 加 sticky 路由，或者只用 WebSocket 传输 |
| 会话存内存 | 改用 cookie 或数据库存会话 |
| 连接数成倍增长 | 加连接池 |

**Rails 8 用 Postgres 的 Solid Queue/Cache/Cable 天然支持多机。**

- 它们都要写入，所以必须连主库。
- 在 `database.yml` 里用 YAML anchor 时，容易继承到错的 host。
- 多数据库加自动角色切换要求 replica 的地址真的指向副本。

来源：<https://ttb.software/2026/03/12/rails-8-multiple-databases-read-replicas-automatic-switching/>，<https://jetthoughts.com/blog/kamal-2-multi-server-deployment-complete-guide/>

**负载均衡选项：**

- **Cloudflare Tunnel 多 connector。** Yoho 已有（#88）。每个 connector 都必须能服务该 tunnel 的全部 hostname，没有会话亲和性。
- **外部负载均衡加 `proxy.ssl: false`。** Yoho 已有。
- **上面的 Edge Server。** 这是新增的、第一方的自托管方案。

### 给 Yoho 的建议

1. **`yoho config check` / `doctor` 的多机就绪检查。** 只在某个 Service 被 Roles 放到多台 Server 时触发。
   - 可写的命名卷或 bind mount 报错或警告（本地上传问题）。
   - Scheduled Job 的目标 Service 在多台 Server 上时发警告。需要先核实现在的行为，roles.md 只写了“run on the owning Server”。
   - Tunnel `replicas` 大于 1 但各 Server 服务的 hostname 不同时发警告。
   - Socket.IO、内存缓存、内存会话这类设置只能靠启发式判断，只做提示。
2. **文档：Rails / Node 多机清单页。** 覆盖：Active Storage 改用 S3；Solid 系列连主库；定时任务和 job 放单独的 Role；Redis adapter；Next.js cache handler；sticky 路由与 WebSocket-only 的取舍；连接池。
3. **Edge Server**（见第一部分）给出不依赖 Cloudflare 的多机负载均衡。

## 结论

- **便宜 VPS 当网关：** Yoho 已经有 WireGuard mesh（VPS 当 hub，源站 `endpoint: none` 主动外连）。缺的是“edge 只跑代理、以 mesh IP 为上游、源站 80/443 只对 edge 开放”这一层，再加上泄露检查。这是一个 issue。今天就要用的话，Cloudflare Tunnel 已经能隐藏源站 IP。
- **分布式 PG：** Kamal 和 Uncloud 都不做。Yoho 继续“方案（recipe）而不是平台”的路线：连接池加只读副本 Connection，3 台机器的 Patroni opt-in 方案（新 ADR），2 台机器保留手动 promote。
- **多机应用层：** 加多机就绪检查和 Rails/Node 清单。负载均衡由 Cloudflare Tunnel、外部负载均衡和新的 Edge Server 三条路覆盖。
