# SMS Hub：ESP32-C3 USB 多串口透明桥短信与 eSIM 管理系统

基于 **电脑（Go 服务端） + ESP32-C3 USB 多串口透明桥 + ML307A/ML307R-DC** 的自托管多终端短信与 eSIM 管理系统。

- **ESP32-C3 只做无状态透明桥**：通过内置 `USB-Serial-JTAG` 复合串口与电脑直连，利用二进制多路复用协议（`Mux Protocol v1`，带 `CRC16-CCITT` 校验）同时桥接最多 **2 路 ML307 蜂窝模组**（硬件 UART + EN 供电控制），彻底移除 Wi-Fi、SoftAP 配网、MQTT 和固件端复杂状态机。接入 USB Hub 即可横向扩展更多模组。
- **电脑（SMS Hub Go 服务）担任大脑**：直接在服务端完成串口热插拔发现、AT 会话调度、纯 Go GSM-7 / UCS-2 / 长短信 PDU 编解码、三层 SMSC 短信中心号码自动兜底（自定义 SMSC > SIM `AT+CSCA?` > 内置全球运营商 MCC/MNC 字典）、纯 Go eUICC ES10b/ES10c 日常管理、`lpac` Profile 下载、SQLite 持久化与 Apprise / OpeniLink 消息分发。

> 本项目涉及硬件接线、ESP32 固件烧录、AT 指令和蜂窝模组调试。部署前请阅读[能力边界](#能力边界与已知限制)与[安全说明](#安全说明)。

![SMS Hub 管理台总览](assets/Overview.png)

## 目录

- [核心能力](#核心能力)
- [系统架构](#系统架构)
- [硬件准备与双槽位接线](#硬件准备与双槽位接线)
- [固件编译与烧录](#固件编译与烧录)
- [快速开始（Docker 与本地运行）](#快速开始docker-与本地运行)
- [管理台使用流程](#管理台使用流程)
- [消息分发](#消息分发)
- [MCP 服务](#mcp-服务)
- [eSIM 与保号](#esim-与保号)
- [配置参考](#配置参考)
- [本地开发与测试](#本地开发与测试)
- [项目目录](#项目目录)
- [故障排查](#故障排查)
- [安全说明](#安全说明)
- [能力边界与已知限制](#能力边界与已知限制)
- [贡献与许可证](#贡献与许可证)

## 核心能力

| 模块 | 能力 |
| --- | --- |
| USB 多串口桥接 | 单块 ESP32-C3 同时驱动 2 路 ML307 模组（Slot 1 100% 兼容旧接线），支持 USB Hub 多桥热插拔自动扫描 |
| 短信收发与兜底 | 纯 Go PDU 编解码（GSM-7 / UCS-2 / UDH 长短信），模组 ME 存储先入库再删除防丢信，空白 `CSCA` 自动按 IMSI MCC/MNC 匹配全球主流运营商 SMSC |
| 多终端管理 | 按 `bridgeId + slot`（如 `c3-dc5475xxxxxx-slot1`）稳定识别终端，展示串口路径、在线状态、号码、ICCID、IMSI、EID、运营商与蜂窝信号 |
| 短信历史 | SQLite 持久化、发送方/接收方/内容搜索、分页、详情、CSV 导出 |
| 远程发送 | 管理台实时同步发送状态及底层 `+CMS ERROR` 诊断详情，并支持为每个 eSIM Profile 单独配置自定义 SMSC |
| 消息分发 | 对接自托管 Apprise API 与双向 OpeniLink Hub；支持多服务、多 Target、标签、模板和结构化路由规则 |
| 诊断工具 | ATI、信号、SIM、网络注册、Ping、自定义 AT 指令、飞行模式和 EN 引脚硬重启 |
| 纯 Go eSIM 管理 | 纯 Go 实现 EID、EUICCInfo2、Profile 列表同步、启用切换与删除；配合 `lpac` 完成新 Profile 下载（支持 Linux/Docker 及配置了 `lpac.exe` 的 Windows） |
| 3GPP Wi-Fi Calling 与拨号 | 纯 Go IKEv2/EAP-AKA + IPSec ESP + SIP/RTP（AMR-WB / AMR / PCMU）VoWiFi 引擎，支持浏览器 WebAudio 双向实时语音通话、SMS over IP 漫游无信号收发与交互式 USSD |
| 订阅保活 | 充值提醒、短信保活、按周期自动切换目标 Profile、发送保活短信并恢复原 Profile |
| 运维能力 | 实时串口/模组日志、敏感操作审计、关联命令执行详情抽屉与 CSV 导出 |

## 系统架构

```text
┌─────────────────────────────────────────────┐
│ 电脑 / 软路由 / 迷你主机（Linux 或 Windows）│
│                                             │
│  ┌───────────────────────────────────────┐  │
│  │ SMS Hub Go 服务 (:8080, CGO_ENABLED=0)│  │
│  │  • SerialMux 串口热插拔发现 & CRC 复用│  │
│  │  • Modem Session AT 状态机 & URC 监听 │  │
│  │  • 纯 Go PDU 编解码 & SMSC 字典兜底   │  │
│  │  • 纯 Go eSIM (ES10b/c) + lpac 下载   │  │
│  │  • SQLite 持久化 / 路由分发 / Vue UI  │  │
│  └───────────────────┬───────────────────┘  │
└──────────────────────┼──────────────────────┘
                       │ USB 数据线（可接 USB Hub 扩展多块桥接板）
                       │ CDC 二进制帧协议 Mux v1 (CRC16-CCITT)
                       ▼
        ┌──────────────────────────────┐
        │ ESP32-C3 USB 多串口透明桥    │
        │  零 Wi-Fi / 零 MQTT / 无状态 │
        │  Slot 1: UART1 + GPIO5 EN    │
        │  Slot 2: UART0 + GPIO10 EN   │
        └──────┬────────────────┬──────┘
               │                │
               ▼                ▼
       ┌──────────────┐ ┌──────────────┐
       │ ML307 模组 #1│ │ ML307 模组 #2│
       │ SIM / eUICC  │ │ SIM / eUICC  │
       └──────────────┘ └──────────────┘
```

### 关键数据流

1. 服务端启动后自动枚举 `/dev/serial/by-id/*`、`/dev/ttyACM*` 或 Windows `COM*`，发送 `HELLO` 握手帧识别刷入透明桥固件的 ESP32-C3，读取芯片 MAC 构造稳定 `bridgeId`。
2. 服务端并发探测桥接板上的 Slot 1 与 Slot 2，自动初始化在线的 ML307 模组（`ATE0`、`AT+CMEE=2`、`AT+CMGF=0`、`AT+CNMI=2,1,0,0,0`）。
3. 模组收到新短信时先存入模组 ME 存储并上报 `+CMTI`（电脑休眠或服务重启期间短信安全保留在模组内）；服务端拉取 `AT+CMGL=4`、解码 PDU、拼接长短信并提交 SQLite **成功后**，才调用 `AT+CMGD` 删除模组缓存。
4. 发送短信时，服务端按 **Profile 自定义 SMSC > SIM 卡 `AT+CSCA?` > IMSI MCC/MNC 内置字典** 解析中心号码，编码 PDU（无需 `\r\n`，严格等待 `>` 提示符），直接透传模组并返回真实 `+CMGS` 或 `+CMS ERROR` 结果。

## 硬件准备与双槽位接线

### 推荐硬件

- ESP32-C3 SuperMini 或兼容开发板（带原生 USB 接口）
- 1～2 块 ML307A / ML307R-DC 核心板（如需更多模组，增加 ESP32-C3 + USB Hub 即可）
- 4G/LTE 天线、Nano SIM 或 eUICC/eSIM 芯片
- 稳定的独立 5V 电源与可靠的数据 USB 线

<img src="assets/photo.png" width="240" alt="ESP32-C3 与蜂窝模组实物" />

### 双槽位引脚定义

引脚定义位于 `code/bridge_protocol.h`，**Slot 1 与旧版单模组接线 100% 兼容**，单模组用户无需改动任何杜邦线：

| 槽位 | ESP32-C3 引脚 | ML307 模组 | 用途 |
| --- | --- | --- | --- |
| **Slot 1（兼容旧接线）** | `GPIO3` (UART1 TX) | `RX` | 向模组 #1 发送 AT 指令 |
| **Slot 1（兼容旧接线）** | `GPIO4` (UART1 RX) | `TX` | 接收模组 #1 响应与 URC |
| **Slot 1（兼容旧接线）** | `GPIO5` | `EN` | 模组 #1 上下电 / 硬重启控制 |
| **Slot 2（可选扩展）** | `GPIO6` (UART0 TX) | `RX` | 向模组 #2 发送 AT 指令 |
| **Slot 2（可选扩展）** | `GPIO7` (UART0 RX) | `TX` | 接收模组 #2 响应与 URC |
| **Slot 2（可选扩展）** | `GPIO10` | `EN` | 模组 #2 上下电 / 硬重启控制 |
| 公共供电 | `GND` | `GND` | 必须共地 |
| 公共供电 | `5V`（建议外接高电流 5V） | `VCC` | 模组供电（双模组峰值电流可达 2A+） |

注意事项：

- **ESP32-C3 与所有模组必须可靠共地**。
- 接入双模组或多块桥接板时，请使用**带外接供电的 USB Hub** 或独立 5V 开关电源为模组供电，避免电脑单口 USB 限流导致模组发射瞬间掉电重启。
- 固件启动时已调用 `esp_log_level_set("*", ESP_LOG_NONE)` 并将 `Serial0` 重映射到 `GPIO6/GPIO7`，不会向模组输出乱码。

## 固件编译与烧录

透明桥固件位于 `code/` 目录，**零第三方库依赖**（无需安装 `pdulib`、`PubSubClient`、`ArduinoJson`），仅依赖官方 Arduino ESP32 核心，编译体积约 300 KB，刷入一次后几乎无需升级。

### 使用 Arduino CLI 编译与烧录

```bash
# 编译（必须开启 USB CDC On Boot）
arduino-cli compile \
  --fqbn esp32:esp32:esp32c3:CDCOnBoot=cdc \
  --build-path build/firmware \
  code

# 烧录（将 COM4 或 /dev/ttyACM0 替换为实际端口）
arduino-cli upload \
  --fqbn esp32:esp32:esp32c3:CDCOnBoot=cdc \
  --port COM4 \
  --input-dir build/firmware \
  code
```

如果使用 Arduino IDE：

1. 安装 `esp32 by Espressif Systems` 开发板包。
2. 选择开发板 `ESP32C3 Dev Module`（或 `MakerGO ESP32 C3 SuperMini`），并将 **USB CDC On Boot** 设为 **Enabled**。
3. 打开 `code/code.ino` 直接点击上传即可。

> 注意：桥接固件在 USB CDC 上运行二进制帧协议，请勿在 SMS Hub 运行期间用串口监视器占用同一 `COM` / `/dev/ttyACM` 端口。

## 快速开始（Docker 与本地运行）

### 方式一：Linux + Docker Compose

1. 将刷好透明桥固件的 ESP32-C3 插入 Linux 主机 USB 口，确认设备节点（通常为 `/dev/ttyACM0` 或 `/dev/serial/by-id/...`）。
2. 编辑 `server/docker-compose.yml`（或 `server/docker-compose.build.yml`），取消 `devices:` 注释并映射实际串口：

```yaml
    devices:
      - /dev/ttyACM0:/dev/ttyACM0
```

> 若需要支持 USB Hub 热插拔多块桥接板，可映射 `/dev/bus/usb` 或按宿主机安全策略配置 cgroup 设备规则。容器入口脚本会自动读取映射串口的 GID 并赋予运行账户访问权限。

3. 启动服务：

```bash
cd server
docker compose up -d
# 或从本地源码构建：
docker compose -f docker-compose.build.yml up -d --build
```

访问 <http://localhost:8080> 打开管理台。

### 方式二：Windows / Linux 原生运行（零 CGO）

服务端完全采用纯 Go 编写（`CGO_ENABLED=0`），在 Windows 与 Linux 上可直接单二进制运行：

```bash
# 构建前端静态资源（首次或修改前端后执行）
cd server/web
npm ci && npm run build

# 启动 Go 服务端（自动扫描所有 COM* / ttyACM* 桥接器）
cd ../api
go run ./cmd/smshub
```

浏览器打开 <http://localhost:8080>，进入“终端”页面即可看到自动发现的桥接器与模组槽位；点击“重新扫描串口”可立即触发端口重扫。

## 管理台使用流程

1. **终端发现与命名**：插入 USB 桥接板后，“终端”页面顶部会显示识别到的 USB 桥接器、固件版本与在线槽位，自动上线已接模组的槽位。可随时修改终端备注名。
2. **Profile 与 SMSC 配置**：在“号码管理”页面可为每个 eSIM Profile 维护国家/地区、本机号码和**自定义 SMSC**（例如 `+12063130004`）。当某些海外漫游 eSIM 卡内未预置 `+CSCA` 时，服务端会自动使用此处配置的 SMSC 或按 IMSI MCC/MNC 字典自动兜底，无需手工发 AT 改卡。
3. **收发短信**：在“历史短信”查看、搜索和导出全部短信；在“发送短信”创建外发任务，页面会实时同步发送进度以及模组底层错误码（如 `+CMS ERROR`）。
4. **诊断与审计**：在“诊断工具”可执行 `ATI`、`AT+CSQ`、SIM/网络查询、自定义 AT 指令、飞行模式切换或 EN 引脚硬重启；在“安全审计”可点击任意命令的关联 ID 打开详情抽屉查看原始返回报文。

## 消息分发

SMS Hub 支持自托管 [Apprise API](https://github.com/caronc/apprise-api) 和 **OpeniLink Hub** 双向通知与机器人控制。配置顺序：

1. 在“消息分发”新增 Apprise API 或 OpeniLink Hub 服务并测试连接。
2. 新增通知 Target，配置消息模板（支持 `{{sender}}`、`{{body}}`、`{{device}}`、`{{timestamp}}`）。
3. 创建路由规则（不同字段间为 **AND**，正文关键词间为 **OR**；无启用规则时默认转发至全部启用 Target）。

## MCP 服务

配置 `SMS_HUB_MCP_TOKEN` 后，服务端在 `/mcp` 暴露 Stateless Streamable HTTP MCP 端点：

```dotenv
SMS_HUB_MCP_TOKEN=replace-with-a-long-random-token
SMS_HUB_MCP_ALLOW_WRITE=false
```

支持 `get_overview`、`list_devices`、`search_sms`、`list_esim_profiles`、`get_command_status` 只读工具，以及在 `SMS_HUB_MCP_ALLOW_WRITE=true` 时开放 `send_sms`、`switch_esim_profile`、`refresh_device_status`。

## eSIM 与保号

- **日常管理（全平台纯 Go 原生支持）**：读取 EID、读取 `EUICCInfo2` 芯片容量信息、同步 Profile 列表、启用/切换 Profile、删除停用 Profile 均由 Go 服务端直接通过串口 `AT+CCHO` / `AT+CGLA` / `AT+CCHC` APDU 完成，**Windows 与 Linux 均开箱即用，不依赖外部工具**。
- **下载新 Profile（`lpac`）**：服务端通过 `stdio` APDU 桥接调用 `lpac` 完成 SGP.22 ES9+ / ES10b 下载安装：
  - Docker 镜像已内置固定版本 `lpac`；
  - Linux 原生环境可在 `server/` 执行 `mise run lpac:install` 自动安装；
  - Windows 原生环境只需将官方编译的 `lpac.exe` 放入 `server/tools/lpac/lpac.exe` 或通过 `LPAC_PATH` 指定路径（默认使用 `winhttp` 后端），即可直接在 Windows 下载新 Profile。
- **订阅保活**：支持周期性充值提醒与自动切卡发信保活（记录原 ICCID -> 切换到保活 Profile -> 等待蜂窝注册 -> 发送保活短信 -> 切回原 Profile -> 推送通知）。

## 配置参考

### 服务端环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `SMS_HUB_API_ADDR` | `:8080` | HTTP API 与 Web 管理台监听地址 |
| `SMS_HUB_DB_PATH` | `server/data/smshub.db` | SQLite 数据库路径 |
| `SMS_HUB_SERIAL_PORTS` | `auto` | 串口发现策略：`auto` 自动扫描，`off`/`none` 禁用串口，或逗号分隔指定端口（如 `COM4,COM5` 或 `/dev/ttyACM0`） |
| `SMS_HUB_SERIAL_BAUD` | `115200` | USB CDC 串口打开波特率 |
| `SMS_HUB_PUBLIC_BASE_URL` | 空（自动推导） | 反向代理或 OpeniLink Webhook 对外公开地址 |
| `SMS_HUB_ADMIN_TOKEN` | 空 | 可选管理台与 `/api/admin/*` 访问令牌；配置后启用 Bearer / `HttpOnly` 安全会话鉴权 |
| `SMS_HUB_CORS_ORIGINS` | 空（严格同源） | 允许跨域访问的额外 Origin 列表（逗号分隔） |
| `SMS_HUB_SERIAL_GID` | 自动探测 | Docker 容器运行账户额外加入的宿主机串口数字组 GID（保障热插拔串口权限） |
| `LPAC_PATH` | 自动探测 | `lpac` / `lpac.exe` 可执行文件路径 |
| `LPAC_HTTP` | Linux 为 `curl`，Windows 为 `winhttp` | `lpac` 使用的 HTTP 传输后端 |
| `SMS_HUB_TIMEZONE` | `Asia/Shanghai` | 通知、统计和保号调度使用的 IANA 时区 |
| `SMS_HUB_MCP_TOKEN` | 空 | MCP Bearer Token；为空时关闭 `/mcp` |
| `SMS_HUB_MCP_ALLOW_WRITE` | `false` | 是否允许 MCP 调用发信与切卡等写操作 |

## 本地开发与测试

```bash
# 后端格式化、静态检查与单元测试
cd server/api
gofmt -w ./cmd ./internal
go vet ./...
go test ./...

# 前端类型检查与生产构建
cd ../web
npm run build
```

或使用 `mise`（在 `server/` 目录下）：

```bash
mise run check
```

## 项目目录

```text
sms_forwarding/
├── code/                         ESP32-C3 USB 双路串口透明桥固件（零外部库依赖）
│   ├── code.ino                  USB CDC <-> 双硬件 UART 非阻塞多路复用主程序
│   ├── bridge_protocol.h         Mux Protocol v1 帧格式、CRC16 与双槽位引脚定义
│   └── firmware_version.*        桥接固件版本定义
├── server/
│   ├── api/                      Go 服务端（CGO_ENABLED=0）
│   │   ├── cmd/smshub/           服务主入口
│   │   └── internal/
│   │       ├── serialmux/        Win32 Overlapped / Linux Termios 串口枚举与帧复用
│   │       ├── modem/            ML307 AT 会话状态机、离线短信拉取与多模组管理器
│   │       ├── pdu/              纯 Go GSM-7 / UCS-2 / UDH 长短信 PDU 编解码
│   │       ├── smsc/             号码清洗与三层 SMSC（含全球 MCC/MNC 字典）解析器
│   │       ├── esim/             纯 Go SGP.22 BER-TLV 与 AT+CSIM/CGLA eUICC 客户端
│   │       ├── vowifi/           纯 Go 3GPP VoWiFi (IKEv2/IPSec/SIP/RTP) 与 PCM16 音频桥
│   │       ├── lpa/              跨平台 lpac stdio APDU 下载器
│   │       ├── mcpserver/        Streamable HTTP MCP 工具服务
│   │       ├── notify/           Apprise 与 OpeniLink 通知推送客户端
│   │       ├── httpapi/          REST / WebSocket 语音流接口与静态前端托管
│   │       └── store/            SQLite 状态持久化与保号调度
│   ├── web/                      Vue 3 + TypeScript + Vite 管理台
│   ├── docker-compose.yml        Docker Hub 镜像部署配置
│   └── docker-compose.build.yml  本地源码构建部署配置
├── scripts/                      固件与 Docker 镜像构建脚本
└── LICENSE                       MIT License
```

## 故障排查

- **插入 ESP32-C3 后管理台未识别桥接器**：
  1. 确认编译烧录时开启了 `CDCOnBoot=cdc`，且使用的是数据 USB 线而非仅充电线。
  2. 检查串口监视器或其他程序是否占用了该 `COM` / `/dev/ttyACM` 端口。
  3. Linux 原生运行请确认当前用户在 `dialout`（或 `uucp`）组；Docker 运行请确认已在 `docker-compose.yml` 中配置 `devices: - /dev/ttyACM0:/dev/ttyACM0`。
- **桥接器在线，但某个槽位未出现或离线**：
  1. 未接模组的空闲槽位会自动静默忽略，属正常现象。
  2. 已接模组但未响应 `AT` 时，请检查 `TX/RX` 是否交叉连接、`GND` 是否共地、`EN` 引脚是否接在 `GPIO5`（Slot 1）或 `GPIO10`（Slot 2），以及 5V 供电电流是否充足。
- **海外漫游卡发送短信报 `+CMS ERROR`**：
  1. 在“安全审计”或“发送短信”查看具体错误码（如 `CMS 330` SMSC 地址未知、`CMS 500` 运营商拒绝或余额不足）。
  2. 如运营商使用特殊短信中心号码，可在“号码管理”中为对应 Profile 填写自定义 `SMSC`（如 `+12063130004`）保存后重试。

## 安全说明

- 管理 API 默认仅放行同源浏览器请求（拒绝跨站 `Origin` 调用）；可通过设置 `SMS_HUB_ADMIN_TOKEN` 开启管理令牌保护（支持 `Authorization: Bearer` 与同源 `HttpOnly; SameSite=Strict` 会话 Cookie）。切勿在未配置鉴权与 HTTPS 反向代理的情况下将 `:8080` 直接裸露到公网。
- 通知服务 Webhook Secret 与 OpeniLink App Token 在读取接口与审计摘要中默认脱敏；SQLite 数据库启用 WAL 与多表关系存储，定期备份 `server/data/smshub.db`。

## 能力边界与已知限制

- 蜂窝通道拨号依赖模组固件支持语音（如 `ML307R-DL`）；对于无语音版的数传模组（如 `ML307R-DC`），可通过内置 **3GPP Wi-Fi Calling (VoWiFi)** 通道借由 SIM/eSIM EAP-AKA 鉴权在电脑端完成浏览器实时语音通话与漫游无信号收发短信（需运营商支持 VoWiFi，且首次激活可能需完成运营商 TS.43/E911 地址登记）。
- 固件与 AT 会话针对 ESP32-C3 原生 USB CDC 与中移物联 ML307A / ML307R 系列验证；接入其他型号 4G 模组可能需微调部分专用 AT 指令（如 `AT+MPING`）。

## 贡献与许可证

本项目基于 [chenxuuu/sms_forwarding](https://github.com/chenxuuu/sms_forwarding) 演进，采用 [MIT License](LICENSE)。
