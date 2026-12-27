# AgentCore 企业级能力补全设计

> 目标:在 AgentTeams 开源版上补齐阿里云 AgentCore 商业版的 7 项企业级能力。
> 依据:`docs/design/agentcore-gap-analysis.md`(官网产品页 + 帮助文档目录 + 官方开源/商业对比截图)。
> 约定:所有新 CRD 加入 `agentteams-controller/api/v1beta1`,RBAC action/kind 加入
> `internal/auth/capability.go`,REST 路由加入 `internal/server/http.go`,
> reconciler 在 `internal/app/app.go` 注册,CRD YAML 通过 `make generate && make sync-crds` 同步到
> `helm/agentteams/crds/`。

## 1. ManagedAgent — 远程纳管 Agent(保留原运行环境)

把任意存量 Agent 服务(SaaS 或自建,非 AgentTeams Worker 镜像)零重写接入平台统一治理。

```yaml
apiVersion: agentteams.io/v1beta1
kind: ManagedAgent
metadata: { name: crm-helper }
spec:
  displayName: CRM 助手          # 展示名
  endpoint: https://crm.internal.example.com/api   # 外部端点(必填)
  protocol: http                  # http | mcp | matrix
  auth:
    mode: platform-consumer       # platform-consumer(网关 consumer key 注入) | none
  teamRef: sales-team             # 可选,加入团队
  capabilities: [crm, sales]      # 能力标签
  healthCheck: { path: /healthz, intervalSeconds: 30, timeoutSeconds: 5 }
  enabled: true
status:
  phase: Ready                    # Pending | Ready | Degraded | Disabled
  matrixUserID: "@crm-helper:..." # 平台内身份(可入房协作)
  consumerName: crm-helper        # 网关 consumer(入站鉴权)
  routeName: managed-crm-helper   # 网关路由(平台成员经网关访问该 Agent)
  lastSeen: ...
  conditions: [...]
```

- Reconciler:`internal/controller/managedagent_controller.go`
  - provision:复用 member provisioner 建 Matrix 用户/房间;经 gateway 包建 consumer + route(指向 endpoint,注入 key-auth);
  - 周期性健康探测写 status(带 3 次有界重试);
  - 删除时回收 Matrix 用户、consumer、route。
- API:`/api/v1/managed-agents`(GET list / POST / GET {name} / PUT / DELETE),RBAC kind `managed-agent`。

## 2. AgentRelease + AgentEndpoint — 生产版本发布与 Endpoint 管理

```yaml
apiVersion: agentteams.io/v1beta1
kind: AgentRelease
metadata: { name: worker-a-v1.2.0 }
spec:
  source: { workerRef: worker-a }        # 或 managedAgentRef
  version: "1.2.0"
  notes: "..."
status: { phase: Deployed, snapshotDigest: "sha256:...", deployedAt: ... }
```

```yaml
apiVersion: agentteams.io/v1beta1
kind: AgentEndpoint
metadata: { name: worker-a-prod }
spec:
  releaseRef: worker-a-v1.2.0      # 当前生产版本
  canary: { releaseRef: worker-a-v1.3.0-rc1, weight: 10 }   # 可选灰度
  host: worker-a.example.com       # 可选;缺省 controller 生成
  requireAuth: true                # 入站必须 consumer key
status:
  url: https://worker-a.example.com
  phase: Ready
```

- Reconciler:`internal/controller/agentrelease_controller.go`(快照 source 的 spec digest,绑定/回滚 = 改 `spec.releaseRef`,受 `agentteams.io/release-blocked` 注解保护)、`internal/controller/agentendpoint_controller.go`(经 gateway 包建/改路由,按 weight 配 canary 目标)。
- API:`/api/v1/agent-releases`、`/api/v1/agent-endpoints`,RBAC kinds `agent-release`、`agent-endpoint`。

## 3. AgentSession + AgentPool — Session 管理与自动弹性

```yaml
apiVersion: agentteams.io/v1beta1
kind: AgentSession
metadata: { name: sess-7f3a, labels: { "agentteams.io/pool": "support-pool" } }
spec:
  owner: { kind: Human, name: alice }     # 或 Worker/ManagedAgent
  poolRef: support-pool                   # 或 workerRef
  idleTimeoutSeconds: 1800
status:
  phase: Active | Idle | Closed
  assignedWorker: support-pool-2
  lastActivity: ...
```

```yaml
apiVersion: agentteams.io/v1beta1
kind: AgentPool
metadata: { name: support-pool }
spec:
  size: { replicas: 2, minReplicas: 1, maxReplicas: 10 }
  scaleOn: { activeSessionsPerWorker: 3 }   # 目标会话密度,超了加副本
  workerTemplate:                         # WorkerSpec 子集(除 name/replicas 外)
    model: qwen3-max
    runtime: qwenpaw
    resources: { cpu: "2", memory: 4Gi }
status:
  replicas: 3
  activeSessions: 7
  workers: [support-pool-0, support-pool-1, support-pool-2]
```

- Reconciler:`internal/controller/agentsession_controller.go`(idle 超时转 Idle/Closed,关闭即解除 Worker 占用)、`internal/controller/agentpool_controller.go`(按模板维护 `support-pool-N` Worker CR;按 Active session 数 / target 密度计算期望副本数,夹在 min/max;缩容先标 `agentteams.io/draining`)。
- API:`/api/v1/agent-sessions`、`/api/v1/agent-pools`,含 `POST /agent-pools/{name}/scale`,RBAC kinds `agent-session`、`agent-pool`。

## 4. IdentityProvider — 企业账号登录与通讯录同步

```yaml
apiVersion: agentteams.io/v1beta1
kind: IdentityProvider
metadata: { name: corporate-idp }
spec:
  type: oidc
  issuer: https://idp.example.com
  clientID: agentteams
  clientSecretRef: { name: idp-secret, key: clientSecret }   # NamespacedSecretRef
  redirectURL: https://agentteams.example.com/api/v1/auth/oidc/callback
  scopes: [openid, profile, email, groups]
  claimMapping: { username: preferred_username, email: email, displayName: name, groups: groups }
  directorySync:
    enabled: true
    intervalSeconds: 300
    teamMapping: { "idp-group-sales": "sales-team" }   # IdP 组 → Team
    deactivateMissing: true             # 目录中消失的用户停用 Human
status: { phase: Ready, lastSync: ..., syncedUsers: 42 }
```

- Auth:`internal/auth/oidc_authenticator.go`(JWKS 校验 ID token;token 颁发复用 dashboard 会话机制);端点
  `GET /api/v1/auth/oidc/providers`、`GET /api/v1/auth/oidc/{provider}/login`(302)、`GET /api/v1/auth/oidc/callback`。
- Reconciler:`internal/controller/directorysync_controller.go`(IdP 目录拉取 → 建/更/停用 Human CR,组映射同步 Team 成员;每次同步写审计事件)。
- RBAC kinds `identity-provider`。

## 5. MCPToolPolicy — Agent 入站鉴权与 MCP 工具级授权

入站鉴权由 #1(consumer + route)与 #2(requireAuth)覆盖;本项补工具级授权:

```yaml
apiVersion: agentteams.io/v1beta1
kind: MCPToolPolicy
metadata: { name: worker-a-github }
spec:
  subject: { kind: Worker, name: worker-a }     # 或 Team / ManagedAgent
  server: github                                 # mcporter 里的 MCP server 名
  allow: [create_issue, list_repos]              # 空 = 全部允许(与 deny 互斥)
  deny: []                                       # 优先于 allow
  enforce: true                                  # false = 仅审计不拦截
status: { evaluatedCalls: 128, blockedCalls: 3 }
```

- 执行点(已实现):`POST /api/v1/mcp-tool-policies/evaluate`(`internal/server/mcptoolpolicy_handler.go`,
  网关/mcporter 调用时判定 + 计数 + 审计);纯函数引擎 `internal/gateway/toolpolicy.go`
  (`EvaluateToolAccess`/`FilterTools`,deny 优先、Team 主体、audit-only 模式)。
  落地结论:`mcp_management.go` 只是 Higress Console 的透明代理(工具发现由网关对上游
  MCP server 实时代理),控制器内不存在静态"工具列表发布"挂接点;publish 期过滤需要在
  Higress 侧以 wasm 插件实现(控制器范围之外)。因此 v1 的治理闭环 = evaluate 调用时判定 +
  全量审计,`FilterTools` 供未来的网关插件/发布管线直接复用。
- API:`/api/v1/mcp-tool-policies`,RBAC kind `mcp-tool-policy`。

## 6. AgentImage — 高代码 Agent 自定义镜像托管

```yaml
apiVersion: agentteams.io/v1beta1
kind: AgentImage
metadata: { name: worker-a-image }
spec:
  source:
    git: { url: https://github.com/acme/agent-img.git, ref: main }
    contextDir: .
    dockerfile: Dockerfile
  push:
    image: registry.example.com/acme/worker-a
    tag: "1.2.0"
    secretRef: { name: registry-cred }      # dockerconfigjson
  buildArgs: { MODEL: qwen3-max }
status:
  phase: Pending | Building | Succeeded | Failed
  imageRef: registry.example.com/acme/worker-a:1.2.0
  digest: sha256:...
  jobName: build-worker-a-image
```

- Reconciler:`internal/controller/agentimage_controller.go`(创建 Kaniko executor Job,轮询 Job 状态写回;
  生成产物可通过 `imageRef+digest` 填入 Worker `spec.image`)。
- API:`/api/v1/agent-images`,RBAC kind `agent-image`。Helm `imageBuilder.serviceAccount` /
  `imageBuilder.builderImage` → `AGENTTEAMS_AGENT_IMAGE_BUILDER_SERVICE_ACCOUNT` /
  `AGENTTEAMS_AGENT_IMAGE_BUILDER_IMAGE`(均已实现,见 values.yaml 与 controller deployment)。

## 7. 云端托管与企业 VPC 接入(Helm + 文档) — 已实现

状态:**已实现**(Helm values + 模板 + 文档 + 校验脚本,全部 opt-in,默认渲染不变)。

- `helm/agentteams/values.yaml` 新增顶层 `vpcAccess:` 段:
  - `gateway.privateIngress`(enabled/className/annotations/hosts/tls):内部 LB 私网 Ingress(class + annotations 驱动,如 ACK intranet ALB/CLB);
  - `controller.service.internal`(ClusterIP + annotations):controller API 内网 Service(`<release>-controller-internal`);
  - `matrix.service.internal`:Tuwunel 额外 ClusterIP Service(仅集群内);
  - `networkPolicy.enabled` + `extraIngress`/`extraEgress`:默认拒绝跨 namespace 入栈、同 namespace 放行;
  - `mtls.gatewaySecretName`:私网 Ingress 的 TLS secret 覆盖(强制单证书,服务 LB 侧 mTLS)。
- 模板:`templates/gateway/private-ingress.yaml`、`templates/controller/internal-service.yaml`、
  `templates/matrix/internal-service.yaml`、`templates/networkpolicy.yaml`;全部 `{{- if }}` 守卫,
  默认安装渲染与旧版完全一致;privateIngress 在非 managed Higress 或缺 hosts 时显式 fail。
- 文档:`docs/deployment/vpc-access.md`(私网拓扑、ACK 内网 SLB 注解示例、NetworkPolicy 指引、TLS/mTLS、企业 IdP 网络打通 checklist)。
- 校验:`tests/check-vpc-access-helm.sh`(默认值零新增资源;各开关开启后对应资源出现;失败模式显式报错)。

## 实施分工

| 工作流 | 内容 | 产出 |
|--------|------|------|
| A(主会话) | 全部 CRD types + register + deepcopy + CRD YAML | api/v1beta1、helm/crds |
| B | ManagedAgent reconciler + API + 测试 | controller/managedagent_*, server |
| C | AgentRelease/AgentEndpoint reconciler + API + 测试 | controller/agentrelease_*, agentendpoint_* |
| D | AgentSession/AgentPool reconciler + API + 测试 | controller/agentsession_*, agentpool_* |
| E | IdentityProvider auth + directory sync + API + 测试 | auth/oidc_*, controller/directorysync_* |
| F | MCPToolPolicy + 执行 + 测试 | gateway/ 或 server/, controller(状态) |
| G | AgentImage reconciler + API + 测试 | controller/agentimage_* |
| H | Helm(VPC/HPA 无关—pool 为控制器弹性)+ 文档 + 校验脚本 | helm、docs、tests/check-* |

集成(主会话收尾):capability.go 注册新 kinds/actions;http.go 挂路由;app.go 注册 reconcilers;
`go build ./... && go test ./...`;CRD sync 校验;更新 `docs/design/agentcore-gap-analysis.md`。
