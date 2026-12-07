# AI Native Call Center

AI Native Call Center 是一个开源呼叫中心，来电先由 AI 接听，需要时再转人工。

电话从 FreeSWITCH 进来后，直接交给语音大模型和客户实时对话。聊什么由模型决定，聊到哪一步、什么时候该转人工由流程决定。转人工时电话进队列，坐席在浏览器里接听（音频由配套的 Chrome 扩展负责）。不管中间有没有转人工，一通电话只留一条通话记录。

部署起来只有三样东西：一个 Go 可执行文件（REST API、事件推送和 Web 界面都在里面）、PostgreSQL 和 FreeSWITCH。

[English](README.md) · [部署文档](deploy/README.md) · [设计文档](docs/design/00-overview.md)（除本页外，文档目前只有英文）

<!-- 录自坐席工作台原型（ui-test / CallDesk）：接听来电、实时转写逐行出现、话后处理。 -->
![坐席工作台：接听来电，实时转写逐行出现，随后进入话后处理](docs/assets/agent-desktop.gif)

## 让 AI 帮你装

把下面这段话发给 Claude Code、OpenCode 或 pi：

```text
请按照 https://github.com/rasonyang/ai-native-callcenter/blob/main/docs/agent-install.md 的说明，用一键安装脚本在这台机器上安装最新发布版的 ai-native-callcenter。先问我用哪家语音厂商、要不要演示数据。在问我电话交换机该对外宣告本机哪个地址之前，先检查这台机器是否暴露在公网上；如果是，按文档里“Host on the public network”（公网主机）一节处理，不要安装或配置 AICC 以外的任何东西。任何时候都不要让我把 API 密钥粘贴到对话里。等 `aicc doctor` 全部通过后，注册 `aicc skill` 打印的 skill，然后告诉我怎么登录、怎么打第一通测试电话。
```

## 一键安装

Linux：

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo sh
```

macOS：

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sh
```

详细说明见 [deploy/one-line-installer.md](deploy/one-line-installer.md)。

## API

所有功能都通过 HTTP API 提供，Web 界面用的也是这套接口。接口文档：<https://rasonyang.dev/ai-native-callcenter/api/>。

## 功能

### AI 接听

来电直接由语音大模型接听，不走按键菜单。程序里内置了一个 SIP 端点，FreeSWITCH 把来电桥接过来，音频直接送给模型。如果厂商能收 G.711，音频就原样透传，中间不解码也不重采样。

### 对话流程

对话交给模型，流程只管阶段。每个阶段有一段指令和一份工具清单，模型只能调用清单里的工具，流程再根据工具的返回结果决定跳到哪个阶段。

有些话需要照原文说，比如开场白、转人工前的提示、结束语。这种情况可以给阶段配一句固定话术：`doubao` 会把这句话直接交给引擎播报，其他厂商是让模型一字不差地念出来。

内置工具可以拒绝请求，比如队列已经关闭。这不算出错，模型会把情况告诉客户，对话照常继续。

人设、规则和音色都写在流程里，跟流程一起发版。

### 转人工

转人工走 `mod_callcenter` 队列。坐席话机响铃的同时，页面会通过 SSE 收到 `PARTY_RINGING` 事件，里面有来电信息和这通电话的 `userData`，可以直接弹屏。通话 ID 在电话进来时就定了，转接后不变，所以坐席接起之前就能看到 AI 和客户前面聊了什么。

坐席的操作都在浏览器里完成，包括切换状态、控制通话和处理回呼。音频不经过页面，由 Chrome 扩展 [web-sip-phone](https://github.com/rasonyang/web-sip-phone) 负责（代码在另一个仓库）。坐席登录后，扩展用系统下发的 SIP 账号自动注册。扩展没有拨号盘，接听、保持、挂断都是页面调 REST 接口，后端再通过 ESL 的 `uuid_phone_event` 通知话机。

主管可以看实时看板、队列和坐席列表。

### 通话记录和录音

一通电话不管经过几段（AI 接听、排队、坐席通话），都只有一条 CDR、一份转写和一个录音文件。录音可以存本地磁盘，也可以存兼容 S3 的对象存储。

### 语言和语音厂商

界面和机器人都支持中文和英文。

一套部署只用一家语音厂商，启动时选定，不会按通话语言切换。中国大陆可以用 `qwen`（通义千问）或 `doubao`（豆包），其他地区可以用 `openai`、`grok` 或 `gemini`。也可以选 `gateway`，接自己搭的 Realtime 网关，例如 [cascade-realtime-gateway](https://github.com/rasonyang/cascade-realtime-gateway)。

`openai`、`grok`、`qwen` 和 `gateway` 用同一套协议，共用一个客户端，区别只在 profile。`doubao` 和 `gemini` 的协议不一样，各有各的客户端。接入新厂商的方法见 [docs/provider-extension.md](docs/provider-extension.md)。

## 架构

```
                    ┌─────────── 一个 Go 可执行文件 ───────────┐
  来电 ──▶ FreeSWITCH ──▶ SIP UAS ──▶ 语音厂商（Realtime，端到端语音）
                 │           │
                 │           └─ 流程引擎：阶段、工具、转接
                 │
                 ├─ mod_callcenter 队列 ──▶ 坐席（浏览器 + web-sip-phone）
                 │
                 └─ ESL ──▶ 通话注册表 ──▶ REST + SSE ──▶ Web 界面
                                                 │
                                            PostgreSQL
```

FreeSWITCH 的用户目录和 `mod_callcenter` 队列配置都放在数据库里，由 Lua 脚本读出来交给它。拨号计划是静态 XML，里面不写判断逻辑，每通电话都交给 Lua 脚本查数据库决定怎么走。所以加分机、加队列、加号码只需要改数据库，路由规则本身变了才要动 FreeSWITCH 的配置文件。

看代码之前，先了解两点：

- 领域模型沿用 Genesys 的思路。一通电话（call）下面有多个参与方（party），单个参与方的事件叫 `PARTY_*`，整通电话的事件叫 `CALL_*`。
- 每通在线电话是一个 actor。只有一个 goroutine 能改它的状态，其他 goroutine 要读，就发消息向它要一份快照，所以 `internal/telephony` 里的通话状态没有加锁。AI 这条腿是例外，它的几个 goroutine 要共享播放和记录状态，用了互斥锁。

完整设计在 [`docs/design/`](docs/design/)，建议从[总览](docs/design/00-overview.md)看起。

## 从源码构建

```sh
make dev-up            # 用 Docker 启动 PostgreSQL
cd web && npm install && npm run build && cd ..
make build             # 生成 bin/aicc，前端已经打包在里面
./bin/aicc useradd -username admin -password '…' -role ADMIN
./bin/aicc
```

开发前端时运行 `make web-dev`，Vite 监听 5173，接口请求转发给 8080 上的后端。

提交代码前跑一遍：

```sh
go test -race ./...    # 必须带 -race，它在这个项目里查出过真实的 bug
make lint              # go vet、gofmt、oxlint
make api-check         # 检查接口定义，以及生成的代码是否和它一致
```

HTTP API 以 [`docs/openapi.json`](docs/openapi.json) 为准，Go 服务端和 TypeScript 客户端的代码都由它生成。改接口时先改 `openapi.json`，再运行 `make api-generate`，最后写实现，顺序不能反。

## 二次开发

- 接入新的语音厂商：协议兼容 OpenAI Realtime 的，加一个 profile 就行，不用写新客户端。见 [`docs/provider-extension.md`](docs/provider-extension.md)。
- 编写对话流程：流程是 JSON 文件，加载时会校验。写法见 [`docs/flow-authoring.md`](docs/flow-authoring.md)，[`internal/seed/flows/`](internal/seed/flows/) 里有能直接运行的中英双语示例。
- 新增前端页面：按 [`web/CLAUDE.md`](web/CLAUDE.md) 里的设计规范来，这份规范是强制的。
- 对接业务系统：另写一个服务，让流程通过后端地址调用它，对接代码不放进本仓库。见 [`CONTRIBUTING.md`](CONTRIBUTING.md#integrations-live-outside-the-tree)。

## 项目状态

人工坐席、AI 接听、Web 界面和安装部署都已完成，并在真实的 FreeSWITCH 和语音厂商上测试过。

本项目不做 ASR + LLM + TTS 级联，以后也不会放进这个进程。需要级联的话，可以单独起一个服务，对外提供同样的 Realtime 协议，例如 [cascade-realtime-gateway](https://github.com/rasonyang/cascade-realtime-gateway)。

## 许可证

Apache-2.0，见 [LICENSE](LICENSE)。
