# AI Native Call Center

[English](README.md)（除本页外，文档目前只有英文）

AI Native Call Center 是一个开源呼叫中心，来电先由 AI 接听，需要时再转人工，也支持 AI 批量外呼。[安装和使用都可以交给你的 coding agent。](#让-ai-帮你装)

<!-- 录自坐席工作台原型（ui-test / CallDesk）：接听来电、实时转写逐行出现、话后处理。 -->
![坐席工作台：接听来电，实时转写逐行出现，随后进入话后处理](docs/assets/agent-desktop.gif)

部署起来只有三样东西：一个 Go 可执行文件（REST API、事件推送和 Web 界面都在里面）、PostgreSQL 和 FreeSWITCH。语音模型用的是厂商的云端端到端语音服务：OpenAI、Grok、Gemini、通义千问（Qwen）或豆包（Doubao）；也可以通过兼容 OpenAI Realtime 协议的网关，接入 ASR + LLM + TTS 级联方案。

```mermaid
flowchart LR
    Caller([来电]) --> FS[FreeSWITCH]

    subgraph Binary ["一个 Go 可执行文件"]
        direction TB
        SIP["SIP UAS<br/><i>流程引擎：<br/>阶段、工具、转接</i>"]
        Reg["通话注册表"]
        API["REST + SSE"]
        Web["Web 界面"]
        Reg --> API --> Web
    end

    FS -->|SIP / RTP| SIP
    SIP -->|Realtime S2S| Provider([语音厂商<br/><i>端到端语音</i>])
    FS -->|mod_callcenter 队列| Agents([坐席<br/><i>浏览器 + web-sip-phone</i>])
    FS -->|ESL| Reg
    API <--> DB[(PostgreSQL)]
```

## 安装

### 让 AI 帮你装

把下面这段话发给 Claude Code、Pi 或 OpenCode：

```text
请按照 https://github.com/rasonyang/ai-native-callcenter/blob/main/docs/agent-install.md 的说明，用一键安装脚本在这台机器上安装最新发布版的 ai-native-callcenter。先问我用哪家语音厂商、要不要演示数据。在问我电话交换机该对外宣告本机哪个地址之前，先检查这台机器是否暴露在公网上；如果是，按文档里“Host on the public network”（公网主机）一节处理，不要安装或配置 AICC 以外的任何东西。任何时候都不要让我把 API 密钥粘贴到对话里。等 `aicc doctor` 全部通过后，注册 `aicc skill` 打印的 skill，然后告诉我怎么登录、怎么打第一通测试电话。
```

还没部署，也可以先让 AI 写通话流程或对接代码。给它装上 aicc skill，它就知道这套系统怎么用：

```sh
npx skills add rasonyang/ai-native-callcenter
```

部署好以后，请换成系统自带的 skill，它和你安装的版本一致。用上面那段话安装时，AI 会做这一步；手动操作见 [Register the skill](docs/agent-install.md#6-register-the-skill)。

### 一键安装

Linux：

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo sh
```

macOS：

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sh
```

详细说明见 [deploy/one-line-installer.md](deploy/one-line-installer.md)，完整部署文档见 [deploy/README.md](deploy/README.md)。

## API

所有功能都通过 HTTP API 提供，Web 界面用的也是这套接口。接口文档：<https://rasonyang.dev/ai-native-callcenter/api/>。

## 功能

### AI 接听

来电直接由语音大模型接听，不走按键菜单。程序里内置了一个 SIP 端点，FreeSWITCH 把来电桥接过来，音频直接送给模型。如果厂商能收 G.711，音频就原样透传，中间不解码也不重采样。

### 对话流程

流程把一通电话分成几个阶段。每个阶段有一段指令和一份工具清单，模型只能调用清单里的工具，流程再根据工具的返回结果决定跳到哪个阶段。阶段之内怎么说，由模型决定。

有些话需要照原文说，比如开场白、转人工前的提示、结束语。这种情况可以给阶段配一句固定话术：`doubao` 会把这句话直接交给引擎播报，其他厂商是让模型一字不差地念出来。

内置工具可以拒绝请求，比如队列已经关闭。这不算出错，模型会把情况告诉客户，对话照常继续。

人设、规则和音色都写在流程里，跟流程一起发版。

### 转人工

转人工走 `mod_callcenter` 队列。坐席话机响铃的同时，页面会通过 SSE 收到 `PARTY_RINGING` 事件，里面有来电信息和这通电话的 `userData`，可以直接弹屏。通话 ID 在电话进来时就定了，转接后不变，所以坐席接起之前就能看到 AI 和客户前面聊了什么。

坐席的操作都在浏览器里完成，包括切换状态、控制通话和处理回电。音频不经过页面，由 Chrome 扩展 [web-sip-phone](https://github.com/rasonyang/web-sip-phone) 负责（代码在另一个仓库）。坐席登录后，扩展用系统下发的 SIP 账号自动注册。扩展没有拨号盘，接听、保持、挂断都是页面调 REST 接口，后端再通过 ESL 的 `uuid_phone_event` 通知话机。

主管可以看实时看板、队列和坐席列表。

### 外呼

坐席外呼是点击拨号：先呼坐席自己的话机，坐席接起后再拨客户号码。

AI 外呼以外呼活动的形式进行。一个活动选定一个中继号码作为主叫号码，呼叫一批联系人；客户接听后，由这个中继号码绑定的流程和客户对话。系统先呼客户，客户接听后才创建 AI 这一路通话。每个活动可以设置拨打时段（按联系人所在时区计算）、重呼策略和并发上限。外呼活动的通话不转人工，结果是每个联系人的一条线索，由坐席通过回电跟进。

所有外呼都会先查免打扰名单。单通外呼（坐席外呼或 AI 外呼）也可以直接调 API 发起。

### 通话记录和录音

一通电话不管经过几段（AI 接听、排队、坐席通话），都只有一条 CDR、一份转写和一个录音文件。录音可以存本地磁盘，也可以存兼容 S3 的对象存储。

### 语言和语音厂商

界面和机器人都支持中文和英文。

一套部署只用一家语音厂商，启动时选定，不会按通话语言切换。中国大陆可以用 `qwen`（通义千问）或 `doubao`（豆包），其他地区可以用 `openai`、`grok` 或 `gemini`。

想用 ASR + LLM + TTS 级联方案，先部署 [cascade-realtime-gateway](https://github.com/rasonyang/cascade-realtime-gateway)：它负责级联，对外兼容 OpenAI Realtime 协议。再把语音厂商选为 `gateway`，并填上这个网关的地址。本项目不在进程内做级联，以后也不会。

## 设计要点

FreeSWITCH 的用户目录和 `mod_callcenter` 队列配置都放在数据库里，由 Lua 脚本读出来交给它。拨号计划是静态 XML，里面不写判断逻辑，每通电话都交给 Lua 脚本查数据库决定怎么走。所以加分机、加队列、加中继号码只需要改数据库，路由规则本身变了才要动 FreeSWITCH 的配置文件。

看代码之前，先了解两点：

- 领域模型沿用 Genesys 的思路。一通电话（call）下面有多个参与方（party），单个参与方的事件叫 `PARTY_*`，整通电话的事件叫 `CALL_*`。
- 在 `internal/telephony` 里，每通在线电话是一个 actor。只有一个 goroutine 能改它的状态，其他 goroutine 要读，就发消息向它要一份快照，所以通话状态不用加锁。

完整设计在 [`docs/design/`](docs/design/)，建议从[总览](docs/design/00-overview.md)看起。

## 从源码构建

```sh
make dev-up                       # 用 Docker 启动 PostgreSQL
cd web && npm install && cd ..    # 只需执行一次
make build                        # 生成 bin/aicc，前端已经打包在里面
./bin/aicc useradd -username admin -password '…' -role ADMIN
./bin/aicc
```

开发前端时运行 `make web-dev`，Vite 监听 5173，接口请求转发给 8080 上的后端。提交代码前运行 `make test`（Go 测试带 `-race`，然后是前端测试）、`make lint` 和 `make api-check`。

Go 服务端和 TypeScript 客户端的代码都由 [`docs/openapi.json`](docs/openapi.json) 生成，所以改接口要从它开始：先改 `openapi.json`，再运行 `make api-generate`，最后写实现。

## 二次开发

- 接入新的语音厂商：`openai`、`grok`、`qwen` 和 `gateway` 共用一个 Realtime 客户端，区别只在 profile，所以协议兼容 OpenAI Realtime 的新厂商加一个 profile 就行。`doubao` 和 `gemini` 的协议不一样，各有各的客户端。见 [`docs/provider-extension.md`](docs/provider-extension.md)。
- 编写对话流程：流程是 JSON 文件，加载时会校验。写法见 [`docs/flow-authoring.md`](docs/flow-authoring.md)，[`internal/seed/flows/`](internal/seed/flows/) 里有能直接运行的中英双语示例。
- 新增前端页面：按 [`web/AGENTS.md`](web/AGENTS.md) 里的设计规范来，这份规范是强制的。
- 对接业务系统：另写一个服务，让流程通过后端地址调用它，对接代码不放进本仓库。见 [`CONTRIBUTING.md`](CONTRIBUTING.md#integrations-live-outside-the-tree)。

## 项目状态

人工坐席、AI 接听、Web 界面和安装部署都已完成，并在真实的 FreeSWITCH 和语音厂商上测试过。

## 许可证

Apache-2.0，见 [LICENSE](LICENSE)。
