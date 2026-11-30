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
- kamal-proxy 本身接受多个 target 轮询：Yoho 固定的版本已经按逗号分隔传 `--target`（`internal/proxy/proxy.go:462-465`）。但健康检查只在 deploy 时做，没有运行时摘除宕机的 target。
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

### 给 Yoho 的建议：Edge Server（评审后修订版）

**结构：**

```
客户端 ──HTTPS──▶ edge VPS（公网唯一入口，mesh hub）
                   Caddy：ACME、主动+被动健康检查、负载均衡
                   │  WireGuard mesh（IPv4）
                   ▼
   origin1: yoho-proxy 只绑 mesh IP:80 ──▶ web 容器（本机零停机切换照旧）
   origin2: yoho-proxy 只绑 mesh IP:80 ──▶ web 容器
```

**已有：**

- WireGuard mesh：hub 加外连的 `endpoint: none`（ADR 0018）。
- 每台 Server 一个 kamal-proxy，本机零停机切换（ADR 0004）。
- `proxy.bind`：Proxy 发布端口的绑定地址，默认绑所有网卡（`internal/config/types.go:324`）。
- Roles 和 Connection 防火墙（ADR 0017/0019）。
- Cloudflare Tunnel 多 connector（#88）。

**设计要点：**

1. **源站保留自己的 yoho-proxy，edge 不直连容器。**
   - 评审确认：edge 直接以 `meshIP:容器端口` 为上游会破坏零停机。新旧容器不能同时占用同一个端口；每次 `kamal-proxy deploy` 都会替换整份 target 列表（`internal/deploy/cutover.go:613-648`）。
   - 修订后，源站的 yoho-proxy 用 `proxy.bind` 只绑 mesh IP，照旧在本机做健康门控切换。
   - edge 的上游固定为 `源站meshIP:80`，只有 Server 集合变化时才改。普通 deploy 不碰 edge。

2. **edge 跑 Caddy（固定 digest），不用 kamal-proxy。**
   - kamal-proxy 的健康检查只在 deploy 时做，不会持续探活、自动摘除宕机的源站。Caddy 有 ACME、主动和被动健康检查、负载均衡。
   - Caddy 的 ACME 存储放在 Yoho 自有的 volume；关闭 admin API。
   - Caddyfile 只在 Server 集合或 hostname 变化时重新生成。
   - 健康检查必须使用 Service 已保存的探针（`health_path`、`health_port`），并带正确的 Host 头经源站 Proxy 转发。不能写死 `/up`（`internal/proxy/proxy.go:475-482`）。

3. **源站 TLS 关闭，edge 终止 TLS。**
   - 源站只绑 mesh IP，ACME 签不了证书。edge 前置的 Service 在 `proxy.tls: true` 时校验直接报错。
   - 客户端 IP：Yoho 目前从不传 `--forward-headers`，经过两层代理后真实 IP 会丢。需要新增这个选项：源站 Proxy 信任 edge 传来的 `X-Forwarded-For` 和 `X-Forwarded-Proto`。

4. **源站不能有公网监听，光靠防火墙不够。**
   - `endpoint: none` 只决定 WireGuard 的连接方向，不会关闭公网监听。
   - Connection 防火墙只匹配私网目的地址；Proxy 默认 `80:80`、`443:443` 绑所有网卡，公网 IPv4 和 `[::]` 照样可达。
   - 要求：edge 前置的源站必须设置 `proxy.bind` 为 mesh IP。每个 ingress 端口（包括 8080 之类的非 80/443 端口）都必须只绑私网地址，否则校验报错。
   - mesh 只有 IPv4，edge 自己可以在公网 IPv6 上监听。

5. **源站必须是专用 Server。**
   - 一台 Server 上的 yoho-proxy 由多个 App 共享。只给其中一个 App 改绑或关 80/443，会把同机的其他 App 一起断掉。
   - 所以 edge 前置的源站不能同时运行其他 App 的 Proxy 路由：检测到冲突就拒绝，防火墙只调整 Yoho 自有的端点。

6. **edge 必须是 mesh hub（需要修订 ADR 0018）。**
   - 现在 hub 是“按名字排序后第一台有公网 endpoint 的 Server”，与任何 edge 标记无关。
   - 修订为：有 edge 标记时 hub 就是 edge，否则维持原规则。要写清楚现有 mesh 怎么迁移。
   - 这样 edge 同时成为 mesh 中继和入口的单点，文档要明说。
   - `yoho mesh up` 会移除 Yoho 文件里没有的 peer。多个 App 各自用一份 Yoho 文件共享同一台 edge 时，会互相驱逐对方的 peer。第一版只支持一份 Yoho 文件独占 edge，校验要能发现这种情况。

7. **Proxy-only Server 的生命周期。**
   - 现在 Role 不能为空，`serverHasProxy` 对没有放置 proxied Service 的 Server 返回 false（`internal/config/roles.go:61-63`、`internal/cli/roles.go:108-117`）。
   - edge 需要纳入以下流程：Proxy 启动、加锁、路由所有权、Release 记录、rollback。

8. **一台源站宕机时的锁和 preflight。**
   - 现在 Destination 级别的锁和 preflight 要求每台 Server 都能连上（ADR 0019）。
   - 源站宕机后，Caddy 会自动摘除它。但是要用 deploy 移除它，必须先改 Yoho 文件。
   - 需要设计“跳过不可达源站”的明确开关，或者给出文档化的移除流程。

9. **上线顺序（最危险的一步）。**
   - 依次是：先部署 edge 并验证可用；切 DNS；最后把源站的 Proxy 改绑 mesh IP。
   - 改 `proxy.bind` 会重建 Proxy 容器，顺序反了就是停机。

10. **泄露检查分两层。**
    - `config check` 只做静态检查：`proxy.bind`、`tls`、hub 等于 edge、专用源站。不建网络连接，与 `--offline` 一致。
    - `yoho doctor` 从明确的观测点做 DNS 和可达性探测：源站公网 IPv4、IPv6 的 80/443；A/AAAA 记录是否指向源站。测不了的地址族报告为 unknown，不能当作通过。

11. **SSH 不做自动收口。**
    - 不提供“把 SSH 搬进 mesh 然后关掉公网 22”的自动化。
    - 原因一：`endpoint: none` 时，hub 的 UDP 放行名单是用 SSH 主机名解析出来的公网出口 IP。把 `ssh` 改成 mesh 地址会破坏这个放行名单（`docs/site/mesh.md:21-23`）。
    - 原因二：tsnet Gate 只在 tailnet 上提供 Gate 协议，不暴露主机 sshd，而且 Roles 不允许 scoped access（ADR 0023、`internal/config/roles.go:42`），不能拿它当运维 SSH。
    - 文档建议：公网 SSH 只放行自己的 IP，或者用主机级 Tailscale 或 bastion。前提是有一条独立验证过的恢复路径。

12. **出站流量泄露只写文档，不解决。** 包括邮件、webhook、抓取远程资源。

13. **第二台 edge 放到 backlog。** 原因有两个：mesh 只有一个 hub，hub 冗余要先设计；两台 edge 各自做 HTTP-01 会遇到 #88 已经拒绝的多机 ACME 问题，需要共享证书存储或改用 DNS-01。

**不做：** 自研隧道协议；Pangolin 式常驻控制面（ADR 0003）。想零自建的用户继续用 Cloudflare Tunnel，它已经能隐藏源站 IP。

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

### 给 Yoho 的建议（评审后修订版）

已有：

- PG 主从方案，带手动、有 fencing 的 `yoho db promote`（只支持 Postgres）。
- MariaDB 主从方案，promote 是另一套文档化的手动流程，没有 `db promote` 和 fencing 日志（ADR 0021）。
- `instances: true` 实例 Connection、mesh 防火墙、Backup drill。

1. **Patroni：不做方案，也不做 spike，只把阻塞点记进 backlog。** 采纳 fable 的意见，三家评审也一致。阻塞点：
   - **Roles 建模不了。** etcd 和 Patroni 节点之间要互相连接，会形成依赖环；`instances: true` 不允许自己消费自己。
   - **deploy 会停掉 leader。** deploy 按名字顺序以 stop-first 方式重启 Stateful Service，会停掉 leader，触发 Patroni 自己做 failover。这与 ADR 0021 的“没有自动故障转移”和 `high-availability.md` 冲突。
   - **Backup 跟不上 leader。** Backup 静态绑定一台 Server，leader 变了它不会跟着走。
   - **一台宕机就没法部署。** Destination 级别的锁要求每台 Server 都可达。
   - **管理端口暴露。** Patroni REST 管理端口（`/failover`、`/config`）会被同机的 web 容器访问到（防火墙按 Server 放行，不按容器）。

   文档继续写：“用托管数据库，或者自己在 Yoho 之外运维集群，当作外部端点使用。”

2. **只读副本 Connection：先列为设计问题，不直接改示例。** 评审发现两个问题：
   - 在现有示例上加一条指向 standby 的 replica Connection，会形成 Server 依赖环：`a` 上的 web 依赖 `b` 上的 standby，而 `b` 上的 standby 又依赖 `a` 上的主库。
   - promote 之后，两条 Connection 会抢同一个端口；而 replica 如果改指向已被 fence 的旧主库，又会让 consumer 的 deploy 失败（`internal/composefile/roles.go:85-90`、ADR 0021）。

   需要先定：独立的 consumer Server 布局；promote 时 replica 的临时回退（回退读主库，或者暂时移除 replica Connection），standby 恢复流复制后再加回来。连接池（PgBouncer）可以当作同机 Compose 服务，通过本机 DNS 访问。注意 `release_command` 跑 migration 要绕过 transaction pooling。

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

### 给 Yoho 的建议（评审后修订版）

评审确认，原先建议的检查大多已经存在，或者检查对象搞错了：

- 多 Server 加持久卷或可写 bind 已经是硬错误（`internal/composefile/roles.go:32-36`），保留，不降级为警告。
- 多 Server 的 Backup 目标已经报错（`internal/cli/roles.go:89-97`）。
- Yoho 的 Scheduled Job 和应用自己的 cron（Solid Queue recurring、node-cron）不是一回事。把后者放到一个 Role 上也没用，因为 Role 本身可以跨多台 Server。必须是单 Server、单实例。
- Active Storage `:local` 写的是容器的可写层，没有挂卷，静态检查看不到。

真正要做的：

1. **Tunnel 路由覆盖检查。**
   - `tunnel.replicas` 是每台 Server 的 connector 数，默认 1。同一个命名 Tunnel 的多台 Server 即使各只有 1 个 connector，Cloudflare 也会把任意 hostname 发到任意 connector。
   - 检查应该比较实际 connector Server 之间的 hostname 和 path 覆盖，不看 `replicas > 1`，也不要求同一个 Service 跨 Server。
2. **文档：Rails / Node 多机清单页。**
   - Active Storage 改用 S3。
   - Solid 系列连主库。
   - 应用内定时任务放在单 Server、单实例上。
   - Socket.IO 用 Redis adapter；sticky 路由与 WebSocket-only 的取舍。Caddy edge 可以配 sticky，kamal-proxy 不行。
   - Next.js cache handler。
   - 连接池和连接数计算。
3. **Edge Server**（见第一部分）给出不依赖 Cloudflare 的自托管多机负载均衡。

## 结论

- **便宜 VPS 当网关：** 能做。Yoho 已有 mesh（VPS 当 hub）和 `proxy.bind`。
  - **缺的部分：** edge 上用 Caddy 以源站 mesh IP:80 为上游；源站 Proxy 只绑 mesh IP 并信任 forward headers；edge 等于 hub（修订 ADR 0018）；专用源站；Proxy-only Server 的生命周期；`doctor` 泄露探测。
  - **issue 安排：** 合成一个 issue，先写 ADR。
  - **今天就要用：** Cloudflare Tunnel 已经能隐藏源站 IP。
- **分布式 PG：**
  - Kamal 和 Uncloud 都不做；Patroni 在 Yoho 的模型里做不了，放进 backlog 并写明阻塞点。
  - 继续提供手动 `db promote` 方案，并推荐托管数据库或外部集群。
  - 只读副本 Connection 先做设计。
- **多机应用层：** 补 Tunnel 路由覆盖检查，加 Rails/Node 多机清单文档。负载均衡有三条路：Cloudflare Tunnel、外部负载均衡、Edge Server。

## 评审记录

- 评审方：Codex Astra（gpt-6.2-astra，6×P1、10×P2）、agy（Gemini 4 Neon xhigh，5×P1、8×P2、3×P3）、grok-4.7（5×P1、1×P2）。最后由 fable 对 edge 代理选型和 Patroni 两个决策给出意见。
- **采纳（三家一致）：**
  - edge 直连容器端口会破坏零停机。
  - 源站公网监听靠防火墙挡不住。
  - SSH 收口会锁死运维，tsnet Gate 不是 SSH。
  - hub 选举与 edge 无关。
  - replica Connection 与 promote 冲突。
  - Patroni 与 ADR 0003/0005/0021 冲突。
  - 多机检查大多已存在，Tunnel 检查条件写错了。
- **采纳（单家提出，已核实）：**
  - kamal-proxy 没有运行时摘除（agy），所以 edge 改用 Caddy。
  - Yoho 不传 `--forward-headers`（agy，grep 确认）。
  - edge 健康检查要用已保存的探针（Astra）。
  - Patroni REST 端口暴露（agy）。
  - 只有 `db promote` 是 Postgres 专用（Astra）。
  - `config check --offline` 不做网络探测（Astra、agy）。
- **没有采纳的：** 无。
- **第二轮复核（Astra，同一会话）：** 第一轮的发现全部解决。新增的实现要求已写入 Edge Server issue 的验收标准：
  - `proxy.bind` 按每台源站的 mesh 分配自动推导，不允许写死一个地址。
  - edge 的健康检查必须能穿过源站 Proxy 到达。
  - 信任 forward headers 之前，先把源站入口限制为只接受 edge 的来源。
  - 先签好证书、等旧 DNS TTL 过期，再改绑源站。
  - Caddy 通过受限的 Unix admin socket 平滑 reload。
  - Caddy 配置按每条路由的上游和探针重新对账。
  - 源站 TLS 的有效值要同时检查 `ssl` 和 `tls`。
  - 在 Server 锁内检查线上路由的所有权，确认源站是专用的。
  - `doctor` 探测所有 ingress 端口。
