# Aliyun AgentCore → AgentTeams 商业功能补全方案

> 调研来源:https://www.aliyun.com/product/agentcore + help.aliyun.com AgentCore 帮助文档目录(2026-12-27 抓取)。

## AgentCore 功能全景(商业版)

### 三大核心能力
1. **构建与运行** — 多模式构建入口(托管 Harness / 高代码 / 纳管)、弹性运行时、会话级沙箱
2. **协作与治理** — Team 编排、人机协同、统一身份鉴权、凭据治理、审计
3. **观测与评估** — Workspace 观测、Agent 观测、全链路 Trace、效果评估调优

### 文档目录功能清单
| 领域 | 商业版功能 |
|------|-----------|
| 平台管理 | Workspace 控制(多工作空间)、权限控制(RBAC)、账号集成(SSO) |
| Agent 构建 | 托管 Harness Agent(零代码)、高代码 Agent、纳管 Agent(存量零重写接入) |
| Agent 资产 | 模型与模型连接(多供应商/BYOK)、Skill、MCP、凭证(隔离托管)、Agent 上下文、记忆、知识库、连接器 |
| Agent 协作 | Team 编排、任务动态拆解调度、长任务可中断可恢复、故障自动接管、IM/API/客户端多渠道 |
| 可观测 | Workspace 观测、Agent 观测、调用链/工具链/决策链 Trace、接入云监控 |
| 身份与集成 | Agent 独立身份、入站/出站双向鉴权、账号集成 |
| 安全合规 | 凭证安全(加密托管、Anti-Log、内存加密、缓存自动清除、最小化授权)、全量审计日志、访问控制 |
| 弹性底座 | 秒级弹性伸缩、会话级沙箱强隔离、资产统一管理 |
| 开放接口 | API 参考、AG-UI 协议、SDK 参考 |

## AgentTeams 开源版现状(初步勘察)
- ✅ 多 Agent 协作(Matrix IM、Manager+Worker、人在环)
- ✅ 多种 Harness runtime(openclaw/qwenpaw/hermes/deepseek/openhuman/codex/claudecode)
- ✅ K8s operator + Helm + 本地安装器(弹性底座雏形)
- ✅ Higress 网关(LLM 代理、MCP 托管、consumer key-auth)
- ✅ MinIO 集中存储、Token 计费台账、五道防御性护栏
- ✅ 已有 controller 包:auth(authenticator/authorizer/capability/matrix_authenticator)、audit、credentials、observability、metrics、modelhealth
- ✅ 现有 CRD:Worker / Team / Human / Manager / ModelAccessTable / Loop
- ❓ Workspace/多租户、SSO/OIDC 与通讯录同步、MCP 工具级授权策略、Session CRD 与自动弹性(HPA)、远程纳管 Agent、自定义镜像托管流水线、版本发布与 Endpoint 管理

## 官方对比口径(用户提供截图,AgentCore 官网"开源版与商业版能力对比")

**共同能力**:资产管理、团队管理、任务看板、运行观测
**商业版独有的企业级能力(本次补全目标)**:
1. 企业账号登录与通讯录同步
2. Agent 入站鉴权与 MCP 工具级授权
3. Session 管理与自动弹性
4. 云端托管与企业 VPC 接入
5. 远程纳管 Agent(保留原运行环境)
6. 高代码 Agent 自定义镜像托管
7. 生产版本发布与 Endpoint 管理

## 差距与补全计划

实施设计:`docs/design/agentcore-enterprise-features.md`

| # | 企业级能力 | 落点 | 状态 |
|---|-----------|------|------|
| 1 | 远程纳管 Agent(保留原运行环境) | `ManagedAgent` CRD + reconciler + API | ✅ 完成 |
| 2 | 生产版本发布与 Endpoint 管理 | `AgentRelease` + `AgentEndpoint` CRD + reconciler + API | ✅ 完成(灰度为确定性路径分流,权重路由受 gateway.Client 接口限制,已注释说明) |
| 3 | Session 管理与自动弹性 | `AgentSession` + `AgentPool` CRD + reconciler + API | ✅ 完成(会话密度自伸缩,无需外部 metrics 栈) |
| 4 | 企业账号登录与通讯录同步 | `IdentityProvider` CRD + OIDC 登录/回调 + directory sync reconciler | ✅ 完成(会话复用 Matrix token;目录源 = `<idp>-directory` ConfigMap) |
| 5 | Agent 入站鉴权与 MCP 工具级授权 | ManagedAgent consumer 注入 + Endpoint requireAuth + `MCPToolPolicy` 引擎 + evaluate API | ✅ 完成 |
| 6 | 高代码 Agent 自定义镜像托管 | `AgentImage` CRD + Kaniko Job reconciler + API | ✅ 完成 |
| 7 | 云端托管与企业 VPC 接入 | Helm `vpcAccess`(私网 ingress/内部 Service/NetworkPolicy)+ `docs/deployment/vpc-access.md` | ✅ 完成 |

验证状态(2026-12-27):`go build ./...`、`go test ./...`(全模块)、`tests/check-agentcore-enterprise.sh`、`make check-crd-sync`、`tests/check-vpc-access-helm.sh`、`tests/check-helm-agentteams.sh` 全部通过。

已完成的基础:
- 8 个新 CRD 类型(`agentteams-controller/api/v1beta1/types.go`)+ 注册 + deepcopy
- 8 个 CRD YAML(`config/crd/` 已同步 `helm/agentteams/crds/`,`make check-crd-sync` 通过)
- RBAC:`internal/auth/authorizer.go` 企业级 kind 策略(人类/组长可读、人类可开会话、写仅 L1)
