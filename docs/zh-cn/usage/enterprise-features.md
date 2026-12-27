# 企业级功能(AgentCore 商业版能力对齐)

[English](../../usage/enterprise-features.md) | 中文

AgentTeams 开源版补齐了阿里云 AgentCore 商业版的 7 项企业级能力。本文给出每项功能的
CRD/API 用法;设计细节见 `docs/design/agentcore-enterprise-features.md`,能力映射见
`docs/design/agentcore-gap-analysis.md`。

适用版本:核心 v1.3+(8 个新 CRD 随 chart 一起安装,`kubectl get crd` 可见)。

---

## 1. 远程纳管 ManagedAgent(保留原运行环境)

把任意存量 Agent 服务(SaaS 或自建、任意技术栈)零重写纳入平台:获得平台身份
(Matrix 用户)、入站鉴权(网关 consumer + route)与健康观测。

```yaml
apiVersion: agentteams.io/v1beta1
kind: ManagedAgent
metadata:
  name: crm-helper
spec:
  displayName: CRM 助手
  endpoint: https://crm.internal.example.com/api
  protocol: http            # http | mcp | matrix
  auth: platform-consumer   # 网关注入 consumer key;none = 不注入
  teamRef: sales-team
  capabilities: [crm, sales]
  healthCheck: { path: /healthz, intervalSeconds: 30 }
```

```bash
kubectl get managedagents              # 简写 kubectl get ma
curl -X POST "$CTRL/api/v1/managed-agents" -d @crm-helper.json
```

状态:`status.phase` = Pending/Ready/Degraded/Disabled;`status.consumerName`、
`status.routeName`、`status.lastSeen` 由控制器维护。

与 Edge Worker 的区别:Edge 是在外部主机上运行 AgentTeams Worker 镜像;ManagedAgent
的 Agent 保持原有运行环境不动,只接入身份、鉴权与路由。

## 2. 生产版本发布(AgentRelease)与 Endpoint 管理(AgentEndpoint)

```yaml
apiVersion: agentteams.io/v1beta1
kind: AgentRelease
metadata:
  name: worker-a-v1.2.0
spec:
  workerRef: worker-a        # 或 managedAgentRef
  version: "1.2.0"
  notes: "升级提示词"
---
apiVersion: agentteams.io/v1beta1
kind: AgentEndpoint
metadata:
  name: worker-a-prod
spec:
  releaseRef: worker-a-v1.2.0
  canary: { releaseRef: worker-a-v1.3.0-rc1, weight: 10 }   # 可选灰度
  host: worker-a.example.com   # 缺省控制器生成
  requireAuth: true            # 入站必须 consumer key
```

- 发布 = 创建 AgentRelease(控制器快照 source 配置计算 `status.snapshotDigest`)。
- 上线/回滚 = 修改 AgentEndpoint 的 `spec.releaseRef`(URL 保持不变)。
- 生产冻结:给 Endpoint 加注解 `agentteams.io/release-blocked: "true"`,控制器拒绝切版本。
- API:`/api/v1/agent-releases`、`/api/v1/agent-endpoints`。

## 3. Session 管理与自动弹性(AgentSession + AgentPool)

```yaml
apiVersion: agentteams.io/v1beta1
kind: AgentPool
metadata:
  name: support-pool
spec:
  size: { replicas: 2, minReplicas: 1, maxReplicas: 10 }
  scaleOn: { activeSessionsPerWorker: 3 }   # 会话密度目标
  template:
    model: qwen3-max
    runtime: qwenpaw
    resources: { requests: { cpu: "2", memory: 4Gi } }
```

- 控制器按模板维护 `support-pool-0..N` Worker CR,按池内 Active 会话数 / 目标密度
  自动伸缩,夹在 min/max 之间;缩容先打 `agentteams.io/draining` 注解,不驱赶存量会话。
- 会话:

```yaml
apiVersion: agentteams.io/v1beta1
kind: AgentSession
metadata:
  name: sess-alice-001
  labels: { agentteams.io/pool: support-pool }
spec:
  owner: { kind: Human, name: alice }
  poolRef: support-pool
  idleTimeoutSeconds: 1800
```

  Active 会话空闲超时转 Idle(不再分配新请求);`POST /api/v1/agent-sessions/{name}/close` 关闭。
  `POST /api/v1/agent-pools/{name}/scale -d '{"replicas":5}'` 手动调整(受 min/max 约束)。

## 4. 企业账号登录与通讯录同步(IdentityProvider)

```yaml
apiVersion: agentteams.io/v1beta1
kind: IdentityProvider
metadata:
  name: corporate-idp
spec:
  type: oidc
  issuer: https://idp.example.com
  clientID: agentteams
  clientSecretRef: { name: idp-secret, key: clientSecret }
  redirectURL: https://agentteams.example.com/api/v1/auth/oidc/callback
  scopes: [openid, profile, email, groups]
  directorySync:
    enabled: true
    intervalSeconds: 300
    teamMapping: { "idp-group-sales": "sales-team" }
    deactivateMissing: true
```

- 登录:`GET /api/v1/auth/oidc/corporate-idp/login` → 302 到企业 IdP → 回调建/更 Human
  并颁发平台会话。
- 通讯录同步:目录源为名为 `<idp>-directory` 的 ConfigMap(`users.json`,企业目录服务器
  同步写入);按 teamMapping 同步团队成员,`deactivateMissing` 停用离职账号。每次同步写审计。

## 5. MCP 工具级授权(MCPToolPolicy)

```yaml
apiVersion: agentteams.io/v1beta1
kind: MCPToolPolicy
metadata:
  name: worker-a-github
spec:
  subject: { kind: Worker, name: worker-a }   # 或 Team / ManagedAgent
  server: github
  allow: [create_issue, list_repos]
  deny: [delete_repo]
  enforce: true        # false = 只审计不拦截
```

- 语义:deny 优先;allow 为空 = 全允许;无匹配策略 = 放行。
- 运行时钩子:`POST /api/v1/mcp-tool-policies/evaluate`(网关/mcporter 调用);
  每次判定写审计,`status.evaluatedCalls/blockedCalls` 计数。
- ManagedAgent 的 `auth: platform-consumer` 与 Endpoint 的 `requireAuth` 覆盖入站鉴权。

## 6. 高代码 Agent 自定义镜像托管(AgentImage)

```yaml
apiVersion: agentteams.io/v1beta1
kind: AgentImage
metadata:
  name: worker-a-image
spec:
  source:
    git: { url: https://github.com/acme/agent-img.git, ref: main }
    dockerfile: Dockerfile
  push:
    image: registry.example.com/acme/worker-a
    tag: "1.2.0"
    secretRef: { name: registry-cred, key: .dockerconfigjson }
```

- 控制器创建 Kaniko 构建 Job(超时 30 分钟、backoff 1),完成后
  `status.imageRef`/`status.digest` 可直接填进 Worker `spec.image`。
- 构建 Job 的 ServiceAccount 与 Kaniko 镜像可用 Helm 覆盖:
  `imageBuilder.serviceAccount` / `imageBuilder.builderImage`(默认:namespace default SA +
  官方 executor 镜像;推送凭据始终来自 `push.secretRef`)。
- API:`/api/v1/agent-images`(CRUD)。

## 7. 云端托管与企业 VPC 接入

Helm values(全部默认关闭,不影响默认安装):

```yaml
vpcAccess:
  gateway:
    privateIngress:          # 网关私网入口(如 ACK 内网 SLB)
      enabled: true
      className: alb
      annotations: { alb.ingress.kubernetes.io/address-type: intranet }
      hosts: [agentteams.internal.example.com]
  controller:
    service: { internal: { enabled: true } }   # controller API 仅集群内访问
  matrix:
    service: { internal: { enabled: true } }   # Tuwunel 仅集群内暴露
  networkPolicy:
    enabled: true            # 默认拒绝跨命名空间入站
```

部署与网络 checklist 见 `docs/deployment/vpc-access.md`(含 IdP 连通性要求)。

---

## 合规校验

```bash
bash tests/check-agentcore-enterprise.sh   # CRD 同步/RBAC/路由/reconciler/构建
bash tests/check-vpc-access-helm.sh        # VPC values 渲染
```
