# 算介 API：Ubuntu 24.04 单节点私有部署（DEPLOY-02）

**固定镜像部署准备（DEPLOY-06F-D3）。** R10 历史宿主网络验收基线为源码 SHA `6132c5d8cb5d95e28a6444af4def7da780c2776f`；它不是当前部署镜像。当前固定镜像源码 SHA 为 `fe93204679e85566a965cb452f165089f814e008`，Manifest Digest 为 `sha256:48b24819d54e2a1d0d31486978ddaffe9cdc6e6b4aec28ffdb514f30dcc39d64`，Config Digest 为 `sha256:3e40965f507e189dba61faba396c72e3e671a9cfadfda80f21878e401037c1d2`。发布构建读取源码 `VERSION`，为空时由 Dockerfile 回退到运行时版本 `commit-fe93204679e85566a965cb452f165089f814e008`；OCI `org.opencontainers.image.version` 标签是 `sha-fe93204679e85566a965cb452f165089f814e008`。镜像源码 SHA、运行时版本、OCI Version 与 `manage.sh` 工具 Git SHA 是不同字段，部署和备份中分别核验。前一固定镜像 `7153f13d25a9573e7c782c3646cac8f2b5c0e4f1`（Manifest `sha256:d84c16f373bf4c40473b2d86aeac11f3223cdf90d7814e114ae2116d8a7eabc0`、Config `sha256:767c7469efb6379e98a932df07da075ff51eda164efddc57802c8fe69fcfd237`）及更早经批准的 `bc610398bc61fb5822399bd357ff8fb8488b9be6` 身份仍在备份恢复白名单中；回滚应使用与备份版本匹配的既有工具和镜像。正式服务器路径只允许导入并校验固定 GHCR Digest，`manage.sh build` 明确拒绝冷构建；镜像发布与动态生命周期验收各自需要审批。

当前固定镜像动态入口仅为 `.github/workflows/deploy-02c-lifecycle-acceptance.yml`。在所有者对合并后的精确 `product/v1` SHA 单次授权后，按顺序导入并核验固定镜像、运行 `manage.sh smoke`（复用 `smoke.mjs` 覆盖 Root 登录、注册/充值关闭、API Key、Mock 渠道及文本模型调用），再运行 PostgreSQL 持久化/备份/恢复/日志生命周期验收，最后检查临时状态目录及测试容器、网络、卷残留。运行时检查实际 Smoke 容器无宿主端口且只加入内部隔离网络、私有实例 app 仅发布至 `127.0.0.1`、PostgreSQL 无宿主端口且仅位于实际内部数据库网络。报告仅上传脱敏阶段状态和摘要，不上传凭据、`.env`、备份或完整私有状态；报告/校验和/Artifact 任一失败均不得视为验收成功。R10 及旧 `runner-acceptance.sh` 是历史宿主网络证据，不是当前入口；`HOST_INSTALLATION_ROLLBACK=NOT_RUN`，Runner 生命周期检查也不等于服务器软件包回滚。

Hosted Runner 网络验收分别记录 Docker 安装后基线、网络初始化中间快照、首次网络测试结束后的 `pre-business` 基线和业务清理后的快照。Docker 全局初始化只审核 `postinstall` 到 `pre-business` 的最终持久差异；中间快照中的临时变化只接受已核验的 Docker IPv6 初始化差异、精确 Docker 桥接规则形态及本次 run 的测试资源名；业务清理要求 `pre-business` 与 `after-cleanup` 的防火墙、sysctl、服务、监听及资源清单严格无差异。完整证据缺失或存在未知变化即失败。该流程不代表宿主软件包回滚。Root 初始化容器 stdout 仅承载单个凭据 JSON，阶段诊断仅写 stderr；凭据文件须为宿主 UID/GID 所有、0600 且恢复容器只读挂载，报告不包含凭据值。

## 1. 私有隧道测试与公网生产门禁

本节区分**受控 SSH 隧道私有测试**和**公网生产运营**；测试例外不等于防火墙验收通过，也不降低生产门禁。

受控私有测试仅可用于本次经所有者批准的阿里云日本东京轻量应用服务器实例，并须同时满足：云侧 IPv4 仅放行 TCP 22 和 ICMP，80、443 及业务端口关闭；SSH 使用已核验主机指纹和密钥，deploy 仅按已验证策略转发至 `127.0.0.1:3000`；应用只发布至宿主 `127.0.0.1:3000`，PostgreSQL 只在内部 Docker 网络且没有宿主端口映射；关闭公开注册、充值、供应商接入及公网访问。该实例的 SSH 来源可因管理端动态 IP 暂不设固定白名单，但 TCP 22 仍暴露于公网，必须限定为本次单实例、单一管理隧道测试例外并记录风险。UFW 当前未启用且未通过规则级验收，明确标记为**未验收**，不得称作 PASS。该例外不得复制到其他主机或生产环境。

公网生产仍要求云侧与宿主入站默认拒绝、管理 SSH 来源受限、IPv4/IPv6 暴露逐项核验，并完成 UFW/宿主防火墙与 Docker 规则的独立验证、HTTPS 和公网管理隔离。不得因本次私有测试例外推定生产安全放行。`DEPLOY-UFW-01` 的规则级恢复/回滚实测及 `DEPLOY-KERNEL-01` 的内核兼容性与 Retbleed 处置仍是独立专项，均未通过或关闭。阿里云轻量应用服务器不支持配置 IPv6 地址；其他实例类型仍须独立核查 IPv6 地址、路由和防火墙。

使用所有者批准的专用 Ubuntu 24.04 amd64 主机。建议小流量从 2 vCPU / 4 GiB / 60 GiB SSD 起步；使用已验收的固定 Digest 避免该主机冷构建。另备加密异地备份空间。实际容量以预验和使用量为准。不要在现有 Docker、数据库或网关主机照抄安装。勿启用 Docker direct routing、routed 网络或无防护端口转发；不依赖 UFW 单独兜底 Docker 映射。Docker socket 权限等效宿主高权限，不加入 deploy 的 docker 组，不授予 deploy Docker socket，不开放远程 Docker API。该服务器当前 49 GiB 根盘约有 44 GiB 可用，已满足本阶段安装前的静态空间检查；长期数据库/备份容量仍须在 Linux 上实测。

Docker 安装尚未获批，以下仅为执行计划，不得照此提前安装。获批后先核验现有 Docker/容器包、APT 源及候选依赖；若有冲突先停下审核。仅从 Docker 官方 Ubuntu 24.04 APT 源和签名 keyring 获取包；对照 Docker 官方安装文档核验仓库公钥指纹，使用 `gpg --show-keys --with-fingerprint /etc/apt/keyrings/docker.asc` 留存结果，指纹不符即停止。记录当天仓库中经审核的 `docker-ce`、`docker-ce-cli`、`containerd.io`、`docker-buildx-plugin`、`docker-compose-plugin` 精确版本，再用 apt 的 `package=version` 形式安装，不使用浮动最新版。Docker 官方文档提供查询可用版本并按版本安装的流程；安装后记录包版本和 `docker version` / `docker compose version` 输出。详见 [Docker Ubuntu 官方文档](https://docs.docker.com/engine/install/ubuntu/)。

```bash
sudo apt-get update
sudo apt-get install -y ca-certificates curl git jq openssl util-linux gnupg
sudo install -d -m 0755 /etc/apt/keyrings
sudo curl --fail --silent --show-error --location https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
sudo chmod 0644 /etc/apt/keyrings/docker.asc
sudo tee /etc/apt/sources.list.d/docker.sources >/dev/null <<'EOF'
Types: deb
URIs: https://download.docker.com/linux/ubuntu
Suites: noble
Components: stable
Architectures: amd64
Signed-By: /etc/apt/keyrings/docker.asc
EOF
sudo apt-get update
apt-cache madison docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
# After owner review, set each value to the exact version selected from the signed repository.
ENGINE_VERSION='<approved-exact-version>'
CLI_VERSION='<approved-exact-version>'
CONTAINERD_VERSION='<approved-exact-version>'
BUILDX_VERSION='<approved-exact-version>'
COMPOSE_VERSION='<approved-exact-version>'
sudo apt-get -s install "docker-ce=$ENGINE_VERSION" "docker-ce-cli=$CLI_VERSION" "containerd.io=$CONTAINERD_VERSION" "docker-buildx-plugin=$BUILDX_VERSION" "docker-compose-plugin=$COMPOSE_VERSION"
# Review the simulation and obtain execution approval before replacing -s with a real install.
# After the separately approved install, verify:
sudo docker version
sudo docker compose version
```

上述 `apt-get -s` 只用于模拟，不安装包；正式安装命令须由所有者另行批准并显式使用已审核的精确版本。Compose 脚本要求本机 Unix socket、Engine ≥28、Compose ≥2.24.4；使用经核验的满足版本下限的精确版本。安装前保存 `iptables-save`、`ip6tables-save`、`nft list ruleset`、相关 sysctl、已安装包及 Docker 目录状态；安装后审核 Docker 创建的规则和转发设置，不关闭 Docker 防火墙管理、不设置 `iptables=false` / `ip6tables=false`，也不启用 direct routing、routed 或 `nat-unprotected` 网络。Docker 发布端口会经 Docker 自己的 NAT/过滤路径处理，可能绕过 UFW 常规规则；UFW 不可作为 Docker 端口绑定错误的补偿控制。仅允许经过确认的 `127.0.0.1:3000` 应用映射和无宿主映射的内部 PostgreSQL 网络；安装后重新核对监听、规则和独立外部探测。Docker 官方文档说明其 Linux 网络使用宿主防火墙规则，且发布容器端口可能绕过 UFW；回环绑定和网络模式须按官方端口发布行为单独验证。

若安装验收失败，停止 Docker 服务并用已审核的精确包版本执行回退；只恢复本次安装确实改变的 sysctl 和规则，不清空整套 nftables/iptables，不运行 `docker system prune`，不删除 Docker 数据目录或卷。保存包缓存/版本来源、安装前后规则快照和服务状态。需在独立可丢弃 Ubuntu 24.04 虚拟机先演练安装、规则差异、回滚及残留检查；未完成演练前，不在目标服务器安装。

不得将 deploy 加入 docker 组或授予 Docker socket；Docker 管理操作由 Root 在经过审核的固定 checkout 中执行，或者另行设计并审批严格限定的特权命令。不要使用远程 Docker context。

## 2. 固定镜像并完成隔离验收

获取已合并到 `product/v1` 且经所有者批准的部署工具提交 checkout；执行前记录该部署工具 Git SHA。镜像源码 SHA 与部署工具 SHA 不同，必须分别核对。若 checkout 不可用，用所有者批准的私有介质转送已审阅的 bundle 或补丁；不要把资金候选差异或运行环境秘密一起传输。

```bash
# 分支已由所有者发布时：
git clone --branch product/v1 https://github.com/ztt928999373-ops/new-api.git ~/suanjie-deploy
cd ~/suanjie-deploy
base=d9016478ebe51d39618376dcd44a671c74ca308f
test "$(git rev-parse "$base^{commit}")" = "$base"
git merge-base --is-ancestor "$base" HEAD
git diff --stat "$base" HEAD
```

核验 HEAD 是所有者批准的部署工具提交。仅非秘密的 `deploy/private/init-db.sql` 和 `deploy/private/smoke.mjs` bind-mount 给非 Root 容器用户，应为模式 0644；若 checkout 的 umask 更严格，仅对这两个已核验的源码文件调整可读权限，绝不改 `.env` 或备份权限。当前正式部署目标只能使用本文固定的 GHCR Manifest Digest，运行 `manage.sh import` 拉取并核验，不接受其他 digest/tag，不向该命令传递镜像参数。该固定包公开可拉取；若拉取或身份/许可证校验失败即停止。`manage.sh build` 永远拒绝执行，禁止在 2核4GiB 目标主机冷构建；发布其他镜像必须走独立 D2 审核及批准。

```bash
bash deploy/private/manage.sh import
```

构建只将固定 Git 对象归档传给仓库根 Dockerfile，复用冻结 Bun 依赖、固定构建镜像和后端嵌入前端流程。不会从工作目录复制私有文件，不推送镜像。导入会读取固定 Registry manifest 的原始 OCI JSON，校验其字节 SHA-256 与 pinned manifest digest 一致，并核验 config descriptor digest；随后核对本机 RepoDigest、平台、源码标签、入口及镜像内三份许可文件的 SHA-256。Docker 传统 image store 的 `.Id` 是 config digest；containerd image store 可能用 manifest descriptor digest 作为 `.Id`。工具仅接受这两个与已审核 manifest/config 配对的运行时 ID，并要求现有容器 `.Image` 与本机镜像运行时 ID 完全一致。备份版本清单沿用 `APP_IMAGE_ID` 字段以兼容历史格式，只允许这两个固定值，因此传统与 containerd 存储后端间可恢复同一固定镜像。记录输出的 manifest、config 和运行时 ID。已有同标签镜像不会被导入操作覆盖。镜像标签和本机 Docker 管理员同属信任边界，不是签名证明。

选择并审核官方 PostgreSQL 17 的安全补丁版本。示例为 `17.12-bookworm`，服务器执行时先复核公告。下面使用精确 tag 查得顶层 manifest digest，核实为官方仓库且包含 `linux/amd64` 后采用，不使用浮动 `17` 或 `latest`：

```bash
pg_tag=docker.io/library/postgres:17.12-bookworm
docker buildx imagetools inspect "$pg_tag"
read -r -p '粘贴上面已核验的顶层 sha256 digest: ' pg_digest
[[ $pg_digest =~ ^sha256:[a-f0-9]{64}$ ]] || exit 1
PG_IMAGE="$pg_tag@$pg_digest"
install -d -m 0700 "$HOME/.local/state/suanjie"
smoke_state="$HOME/.local/state/suanjie/smoke-$(date +%s)"
bash deploy/private/manage.sh smoke "$smoke_state" "$PG_IMAGE"
```

仅在 `SMOKE=PASS` 且退出码 0 时继续。使用新项目、新卷以及只有内部网络的 App、PG、固定 Bun 合成上游，无主机映射。脚本在启动前检查实际渲染网络和配置，启动后检查容器绑定；覆盖健康、全新 PostgreSQL、一次性 Root 初始化、加密登录及角色、注册拒绝、支付入口标志关闭、模型 Key 创建与一次 mock 响应（含 usage）。无外部供应商请求，不测试真实资金、SSE 或支付事务。持久化验收会在备份恢复后用合成 Root 凭据再次登录，并分别报告凭据文件读取/解析、登录公钥获取、密码加密、登录 HTTP 状态、登录成功、令牌签发、Root 身份、注册状态、支付合规标志和各充值渠道断言。凭据文件保持 `0600`，以文件 UID/GID 运行只读、移除全部 capabilities 且禁止提权的容器，避免依赖容器 Root 越权读取宿主文件。脚本仅清理本次唯一测试项目的容器、网络、卷，保留私有合成状态目录；失败不打印响应正文、Key、token 或凭据文件内容。若失败，先用本轮专属项目定位问题，不进入下一步，也不关闭访问保护求通过。

## 3. 私有实例及首次管理员

在同一已完成合成验收的 Linux 环境，明确批准私有实例后由所有者执行：

```bash
state="$HOME/.local/state/suanjie/private-01"
bash deploy/private/manage.sh init "$state" "$PG_IMAGE" 3000
bash deploy/private/manage.sh start "$state"
bash deploy/private/manage.sh status "$state"
```

`init` 只创建不可覆盖的新目录（0700）与 `.env`（0600），生成四份独立的 256-bit 随机值：PG 引导管理员密码、应用数据库角色密码、会话密钥、加密密钥。应用数据库角色拥有本库以执行本库迁移，不是超级用户；PG 数据卷不映射宿主端口，应用使用独立 bridge 连库。Redis 留空、批量更新和内存缓存显式关闭。基准版没有候选中的启动门禁；不要改环境、覆盖 Compose 或复用已有卷。应用口只映射宿主 `127.0.0.1:3000`；常规私有实例有出站路由，初期不设置任何外部渠道或支付配置。隔离 smoke 不接入此出站网络。

从经过主机指纹验证的管理端执行，替换 `SERVER`：

```bash
ssh -N -o StrictHostKeyChecking=yes -o ExitOnForwardFailure=yes \
  -L 127.0.0.1:13000:127.0.0.1:3000 deploy@SERVER
```

在该管理机访问 `http://127.0.0.1:13000`，且仅在出现全新设置页时设置唯一 Root 名和密码，关闭演示模式；不要把首次初始化 URL 暴露给其他人。初始化后确认 Root 能登录、公开注册为关、在线充值无支付方式；不确认支付合规、不填收款配置。注册关闭来自基准默认和数据库选项，并非不可修改的门禁；恢复旧数据后尤其要重查。`/api/status` 成功只说明服务健康，不代表登录、支付或对外可用。

当前仅支持可信、单管理员宿主的隧道模式；`SESSION_COOKIE_SECURE=false` **不是公网配置**，SSH 保护远程链路，宿主回环与容器桥仍是本机信任边界。Compose `json-file` 的 `max-size=10m`、`max-file=3` 只约束容器 stdout/stderr；应用写入 `/data/logs` 的持久化文件由 `manage.sh prune-logs` 在应用停止后的手动维护窗口按30天/200 MiB策略清理。这不是持续实时容量限制，不能替代集中式或加密日志导出。若后续批准域名和 HTTPS，先在私网/VPN入口验证 TLS、`SESSION_COOKIE_SECURE=true`、准确 `SESSION_COOKIE_TRUSTED_URL`、明确可信代理地址、阻断公网 setup 和公网管理，并验证 SSE 代理行为；本模板不启用公网反代。适用参考：OWASP ASVS 5.0.0 V6/V7/V12、Authentication/Session Management Cheat Sheets；此合成验收不宣称全面 ASVS 合规。容器环境可由 Docker 管理员读取，禁止发布 `docker inspect` 全文、展开后的 Compose 或私有日志；禁止 `set -x`。密钥不会写入镜像或 Git。

本轮不接入真实供应商、开放注册、充值或收费。受管供应商凭据需要另验 Linux 专用私有 keyring 和数据库记录，不能把 Windows DPAPI 材料复制给 Linux，也不能用旧渠道明文方式绕过。当前基准的 TOTP 运维初始化只支持 SQLite；本 PostgreSQL 配置不启用、不声明支持 TOTP，不用 SQL 伪造 READY。若要开放非隧道管理或接入真实供应商，先单独验收相应能力。

## 4. 备份、重启与恢复

```bash
# 仅首次准备时，在独立秘密管理器外的受控管理机生成 32 字节 keyring 备份密钥，
# 将其安全导入独立秘密管理器。维护时仅将其临时落盘为 0600 文件。
# umask 077; openssl rand -out /secure/offline/keyring-backup.key 32; chmod 600 /secure/offline/keyring-backup.key
# 该密钥不得放在 state、备份目录、同一云账号的对象存储或同一恢复介质中。
# 单独生成 age X25519 identity；加密只需公钥，identity 私钥应进入独立离线秘密库。
# age-keygen -o /secure/offline/backup.agekey; chmod 600 /secure/offline/backup.agekey
export AGE_RECIPIENT="$(age-keygen -y /secure/offline/backup.agekey)"
export PRIVATE_KEYRING_BACKUP_KEY=/secure/offline/keyring-backup.key
# 在维护窗口停止 app，冻结写入后统一备份数据库、app-data、配置和 keyring。
bash deploy/private/manage.sh stop-app "$state"
backup_output=$(bash deploy/private/manage.sh backup "$state")
printf '%s\n' "$backup_output"
# 外层加密使用 age X25519；AGE_RECIPIENT 是独立备份公钥，私钥只存于独立离线秘密库。
# 单独生成 age identity 并登记其公钥；不要把 identity 与 keyring-backup.key 放在同一恢复介质。
backup=$(printf '%s\n' "$backup_output" | sed -n 's/^Backup complete: \(.*\) (contains secrets; encrypt before transfer)$/\1/p')
test -n "$backup"
archive="$backup.tar.zst.age"
set -o pipefail
tar --zstd -C "$(dirname "$backup")" -cf - "$(basename "$backup")" | age -r "$AGE_RECIPIENT" -o "$archive"
age -d -i /secure/offline/backup.agekey "$archive" | tar --zstd -tf - >/dev/null
sha256sum "$archive" > "$archive.sha256"
# 仅传输 .age、其公开 SHA-256 和不含密钥的版本/恢复说明；传输前确认密文可读取。
```

备份目录包含 PostgreSQL custom-format `pg_dump`、`/data` 应用数据/日志 tar、`.env`（DB 密码、Session/CRYPTO secrets）、AES-256-GCM 加密的 `supplier.ring.enc`、`versions.txt` 和 `SHA256SUMS`。整个目录必须再以 age X25519 加密为单一 `.tar.zst.age` 文件；检查和归档明文只留在受控维护机，验证密文可解密并通过 tar 读取后，才允许异地传输。age identity 私钥与 32 字节 keyring 备份密钥分别保管，且都不得与密文放在同一处。`SHA256SUMS` 检查备份目录内文件；外部 `.sha256` 仅校验传输完整性，两者都不能替代 age 认证。Keyring 备份格式带固定魔数和格式版本，使用独立 32 字节密钥；恢复会先验证格式与认证标签、应用镜像源码/Manifest/Config、PostgreSQL 镜像和所有文件哈希，再将 ring 写入新 state 并轮换 active KEK。错误密钥、损坏、权限不合格、未知版本或不匹配镜像均失败关闭。备份密钥文件必须由操作者通过秘密管理器生成，owner-only `0600`，且放在活动 state 和备份目录之外；不生成到普通报告、Git、镜像或 CI。恢复后的旧历史 KEK 保留用于解密既有供应商凭据，新 active KEK 用于后续加密。严禁复制运行中的 `PGDATA`，不要在备份窗口从其他入口并发写库。

此为应用数据库单库逻辑备份，不是 PostgreSQL 集群/全局角色备份；应用角色由固定 PostgreSQL 初始化脚本在新实例生成。目标端必须使用相同固定应用 Manifest/Config Digest 和备份声明的 PostgreSQL 精确摘要，且目标业务版本必须兼容原 schema。备份保留用户、管理员、API Key、余额、渠道密文和业务设置；供应商密文只有与对应 keyring 一起恢复才可解密。备份目录内的哈希只用于完整性检查，不证明来源可信。加密前，先确认全量集合齐备并通过 SHA256 校验；外层加密后再单独核验密文哈希/对象版本。

```bash
# 在新主机先安装经批准的 Docker，导入并校验完全相同的固定应用镜像和 PostgreSQL digest。
# 先校验密文传输哈希，再由独立 identity 解密到 0700 目录。
sha256sum -c "$archive.sha256"
mkdir -m 700 -- "$restore_parent/decrypted"
age -d -i /secure/offline/backup.agekey "$archive" | tar --zstd -xf - -C "$restore_parent/decrypted"
backup="$restore_parent/decrypted/$(basename "${archive%.tar.zst.age}")"
( cd -- "$backup" && sha256sum -c SHA256SUMS )
# 通过秘密管理器单独提供 PRIVATE_KEYRING_BACKUP_KEY（owner-only 0600）。
new_state="$HOME/.local/state/suanjie/recovery-01"
bash deploy/private/manage.sh restore "$new_state" "$TRUSTED_BACKUP" 3001
# restore 只载入到新卷，不启动 app。校验成功后才启动并执行私有验收。
bash deploy/private/manage.sh start "$new_state"
```

DEPLOY-06C 从原私有实例升级时，先固定使用旧版部署工具 `853ce7c757ca8c8b25445db2dbd49b797be46db5` 对原 state 执行 `stop-app` 和 `backup`，不要先用新版工具切换或改写原 state。此旧版实例没有 supplier keyring；旧镜像无需、也不得被要求运行新版 `keyring-*` 命令。保存旧 state、卷及旧工具检出不动，并按前述步骤对旧工具生成的完整备份进行 age 外层加密与校验。待新版部署工具进入获批主线后，使用新版工具将该旧格式备份 `restore` 到新的 state 路径和独立 Docker 项目/卷，再启动并验收。新版工具按旧版源码、镜像和工具 SHA 识别该备份，并为没有 keyring 的旧备份初始化新的空 keyring；旧实例不被覆盖。切换前保留旧 state 和旧卷作为回退点；新实例开始写入后，回切旧实例前必须先停写并处理两边数据差异，不能直接丢弃新写入。

标准跨服务器迁移顺序：

1. 设定维护窗口，记录原实例、固定镜像摘要、部署工具 SHA、PostgreSQL 摘要、供应商 IP 白名单和当前流量入口；通知用户并停止写入。
2. `manage.sh stop-app` 后执行 `manage.sh backup`。核对产物包含上述六个必需数据/清单文件，验证 `SHA256SUMS`，并记录备份时间、来源主机和文件清单（不得记录秘密内容）。
3. 在本地受控环境对完整备份目录执行外层加密，再上传至异地私有存储。Keyring 文件已独立加密，但外层加密仍必须保护 `.env`、数据库及应用数据。至少将外层解密密钥与 keyring 备份密钥分开存储和授权。
4. 在目标云恢复相同固定 app image digest、Config Digest 和 PostgreSQL digest；创建全新 state/卷，解密至私有目录并运行 `manage.sh restore`。设置相同的 `PRIVATE_KEYRING_BACKUP_KEY` 到安全文件；不要覆盖旧 state，不要让源、目标同时接受业务写入。
5. 执行 `manage.sh start` 后，通过 SSH 隧道验证管理员登录、用户与 API Key、余额、渠道、供应商密文可解密、注册/充值/支付关闭、数据库健康、持久化、日志及网络绑定。供应商密钥本身不得输出；完成只读密钥解析探针即可，不发真实模型请求。
6. 新主机出站 IP 变化时，在供应商控制台将新 IP 加入白名单并验证 DNS/TLS/HTTPS；在确认新实例完成验收前保留旧 IP（若平台限额不允许双 IP，必须停写并安排原子切换），完成后再移除旧 IP。
7. 当前为私有 SSH 隧道部署，不存在已批准的 Cloudflare 源站。若未来启用 Cloudflare，先以隧道或受限临时路径验收新源站，再降低 DNS TTL、切换源站/隧道配置并验证 TLS、代理可信边界和健康检查；保留旧源站与原配置至观察期结束。不得为切换临时开放业务端口。
8. 若新主机在切流前失败，保留证据并继续使用旧主机。切流后若目标端尚无写入，可停目标并恢复旧入口；若目标端已产生新写入，不得直接回切旧数据库造成数据丢失，先冻结两端写入、导出/对账增量并由所有者确认恢复点，再决定回切或修复目标端。该工具不提供跨主机双写、复制或自动反向同步。

自动异地备份后续方案：以维护窗口 cold backup 或一致性逻辑快照为源；生成包含完整文件清单、版本和 SHA 的不可变任务目录；先执行外层客户端加密，再用仅允许写入专用前缀的短期云身份上传到私有对象存储。启用服务端版本控制、对象锁/WORM（在保留策略审核后）、生命周期和最小权限；禁止公开 ACL。加密密钥采用独立 KMS/秘密管理器托管并设置双人恢复流程，不能与备份放在同一云账号/故障域。定期执行异地抽样下载、完整性检查和隔离恢复演练，并告警备份年龄、上传失败、容量及恢复失败。自动任务不得把密钥、明文备份、`.env` 或完整路径写入 CI/聊天日志。

密钥轮换：先在秘密管理器生成新的随机 32 字节 keyring 备份密钥；用旧密钥完成当前一份可恢复备份，再用新密钥生成并隔离恢复验证另一份备份。确认新密钥可恢复后切换自动任务并记录密钥版本标识（不记录密钥值）。旧密钥至少保留至所有旧密钥加密的备份超过保留期且恢复演练通过，再由双人审批销毁。应用 keyring 自身的 KEK 轮换是不同操作，不等于备份密钥轮换。

恢复只写入新卷，不覆盖原卷、不自动删除源数据、不做数据库降级。启动前必须审核私有配置；恢复后再次确认管理员和关键业务状态，保持注册、充值、支付关闭。失败时保留目标 state 调查，勿复用部分恢复卷。`HOST_INSTALLATION_ROLLBACK` 仍是独立状态，不因数据库恢复成功而变更。

## 5. 许可证与验收边界

遵循基准 `LICENSE`、`NOTICE`、`THIRD-PARTY-LICENSES.md`；镜像保留三者，UI 保留 New API 贡献者署名、QuantumNous 原项目可见链接；明确标记算介修改。按 AGPL §13 向远程交互用户显著提供与运行镜像对应的免费源码获取方式，含适用的构建及部署材料，不包含运行秘密；许可证合规不能替代供应商转售授权和商业运营审核。固定镜像 PostgreSQL 生命周期验收须在获批后通过手动 Workflow 执行；不在目标服务器冷构建，也不把 CI 结果当作服务器部署验收。
