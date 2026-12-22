# SMS Hub

**基于 `电脑（纯 Go 服务端） + ESP32-C3 USB 双槽透明桥 + ML307A / ML307R-DC` 的自托管多卡短信、eSIM、Wi-Fi Calling 与 AI 联动管理平台。**

- **ESP32-C3 无状态透明桥**：通过原生 `USB-Serial-JTAG` 直连主机，使用 `Mux Protocol v1`（`CRC16-CCITT` 帧校验）单板桥接最多 **2 路 ML307 蜂窝模组**（双硬件 UART + 独立 `EN` 供电控制 + 硬件掉电检测），零 Wi-Fi / 零 MQTT / 零第三方库依赖；配合 USB Hub 可横向扩展任意槽位。
- **Go 服务端全栈控制（`CGO_ENABLED=0`）**：负责串口热插拔发现、AT 状态机与离线缓存拉取、纯 Go GSM-7/UCS-2/长短信 PDU 编解码、三层 SMSC 自动兜底、纯 Go eUICC 管理 + `lpac` 下载、纯 Go 3GPP Wi-Fi Calling（语音/SMS over IP/USSD）、SQLite 持久化、Hermes Webhook 推送与 11 项 MCP 工具。
- **响应式 V2 管理台**：浅/深双主题、可折叠图标侧栏、`Ctrl+K` 全局搜索与移动端底部导航，覆盖双槽会话短信、VoWiFi 拨号、eSIM 保活月历、Hermes/MCP 联动、全链路排障诊断与免重启热备份迁移。

> 本项目涉及硬件接线、ESP32 固件烧录、AT 指令与蜂窝模组调试。部署前建议先阅读 [安全说明](#安全说明) 与 [能力边界与已知限制](#能力边界与已知限制)。

![SMS Hub 管理台总览](assets/Overview.png)

## 目录

- [Web 管理台页面一览](#web-管理台页面一览)
- [系统架构与核心链路](#系统架构与核心链路)
- [快速开始](#快速开始)
- [硬件方案（接线 · v2.2 底板 · 3D 外壳）](#硬件方案接线--v22-底板--3d-外壳)
- [固件编译与烧录](#固件编译与烧录)
- [核心功能指南](#核心功能指南)
  - [双槽短信中心](#双槽短信中心)
  - [电话、Wi-Fi Calling 与 USSD](#电话wi-fi-calling-与-ussd)
  - [eSIM 管理与周期保活](#esim-管理与周期保活)
  - [Hermes 联动与 MCP 服务](#hermes-联动与-mcp-服务)
  - [诊断、日志与审计排障链路](#诊断日志与审计排障链路)
  - [数据备份与跨机热迁移](#数据备份与跨机热迁移)
- [配置参考与 CI/CD](#配置参考与-cicd)
- [项目目录与本地开发](#项目目录与本地开发)
- [故障排查](#故障排查)
- [安全说明](#安全说明)
- [能力边界与已知限制](#能力边界与已知限制)
- [许可证](#许可证)

---

## Web 管理台页面一览

管理台采用浅色 / 深色双主题自适应设计（桌面端支持 60px 图标侧栏折叠与 `Ctrl+K` 模态全局搜索，移动端提供底部快捷导航与自适应布局），分为**核心工作台**与**系统与运维**两组共 8 个入口：

| 分组 | 页面 | 二级视图 / 核心能力 |
| --- | --- | --- |
| **核心工作台** | **运行总览** | 在线终端数、今日短信、分发异常、eSIM 保活提醒与最近短信快捷入口 |
| **核心工作台** | **短信中心** | 按「终端 + 发件人」严格隔离双槽会话、验证码一键复制、跨页持久草稿（登出/401 自动清理）、GSM-7/UCS-2 精确条数预估、全局发短信抽屉与 CSV 导出 |
| **核心工作台** | **电话与 VoWiFi** | 浏览器 WebAudio 双向通话拨号盘、3GPP VoWiFi 隧道配置与链路遥测、交互式 USSD 查询台、通话记录 |
| **核心工作台** | **eSIM 与保号** | `切卡与下载`（纯 Go 切卡 + `lpac` 下载）、`号码台账`（自定义号码与 SMSC）、`保活月历`（周期切卡发信/流量保活与充值提醒） |
| **核心工作台** | **终端与桥接** | USB 桥接拓扑与串口一键重扫、单槽实时信号/运营商/IMEI/ICCID/EID 状态展示、自定义终端备注名 |
| **系统与运维** | **Hermes 联动** | 出站通知服务/渠道/路由规则配置、入站 11 项 MCP 工具热开关与 Token 轮换、默认脱敏 `<MCP_TOKEN>` 的 `config.yaml` / CLI / `SKILL.md` 接入指南 |
| **系统与运维** | **诊断与审计** | `设备诊断`（快捷诊断、高级 Ping/AT、命令结果与历史、单槽电源复位）｜`运行日志`（按槽位/级别/时间窗过滤）｜`操作审计`（支持按 `commandId` 检索并一键返回原命令） |
| **系统与运维** | **备份与迁移** | 数据库体量概览、导出 JSON 迁移包 / SQLite `.db` 单文件快照、本地预检后单事务免重启热导入、跨机迁移 3 步检查清单 |

---

## 系统架构与核心链路

```text
┌──────────────────────────────────────────────────────────┐
│  主机 / 软路由 / 迷你主机（Linux / Docker / Windows）    │
│                                                          │
│  ┌────────────────────────────────────────────────────┐  │
│  │ SMS Hub Go 服务 (:8080, CGO_ENABLED=0)             │  │
│  │  • SerialMux  串口热插拔发现 & CRC16 二进制复用    │  │
│  │  • Modem      ML307 AT 状态机、URC 监听 & ME 拉取  │  │
│  │  • PDU / SMSC 纯 Go GSM-7/UCS-2 编解码 & 三层兜底  │  │
│  │  • eSIM / LPA 纯 Go ES10b/c 管理 + lpac 下载       │  │
│  │  • VoWiFi     纯 Go IKEv2/EAP-AKA/IPSec/SIP/RTP    │  │
│  │  • Notify/MCP Hermes Webhook 推送 & /mcp 11 工具   │  │
│  │  • Store / UI SQLite 持久化、热备份与 Vue 3 管理台 │  │
│  └─────────────────────────┬──────────────────────────┘  │
└────────────────────────────┼─────────────────────────────┘
                             │ USB 数据线（支持 USB Hub 扩展多块桥接板）
                             │ CDC 二进制帧协议 Mux v1 (CRC16-CCITT)
                             ▼
              ┌──────────────────────────────┐
              │ ESP32-C3 USB 双槽透明桥      │
              │ 零 Wi-Fi / 零 MQTT / 无状态  │
              │ Slot 1: UART1 + GPIO5 EN     │
              │ Slot 2: UART0 + GPIO10 EN    │
              └───────┬──────────────┬───────┘
                      │              │
                      ▼              ▼
              ┌──────────────┐ ┌──────────────┐
              │ ML307 模组 #1│ │ ML307 模组 #2│
              │ SIM / eUICC  │ │ SIM / eUICC  │
              └──────────────┘ └──────────────┘
```

### 关键数据流

1. **自动发现与稳定标识**：服务端启动后自动扫描 `/dev/serial/by-id/*`、`/dev/ttyACM*` 或 Windows `COM*`，通过 `HELLO` 握手读取 ESP32-C3 MAC 地址并生成稳定 `bridgeId`（如 `c3-dc5475xxxxxx-slot1`），并发探测双槽位上线。
2. **先入库再删卡（防丢信）**：模组收到短信后先写入模组 ME 存储并上报 `+CMTI`（主机休眠或重启期间短信保留在模组中）；服务端通过 `AT+CMGL=4` 拉取、完成 PDU/UDH 长短信重组并持久化至 SQLite **成功后**，才执行 `AT+CMGD` 清理。
3. **三层 SMSC 兜底发信**：发送短信时按 **Profile 自定义 SMSC > SIM 卡 `AT+CSCA?` > 内置全球运营商 MCC/MNC 字典** 自动解析中心号码，编码 PDU 透传模组并实时回传 `+CMGS` 或 `+CMS ERROR` 诊断详情。

---

## 快速开始

### 方式一：Docker Compose（推荐，自动拉取 GHCR 多架构镜像）

GitHub Actions 会在每次推送后自动构建并发布 `linux/amd64` 与 `linux/arm64` 多架构镜像（内置固定版本 `lpac v2.2.1`）：`ghcr.io/mr-chenh/sms_relay:latest`。

1. 将刷好透明桥固件的 ESP32-C3 接入 Linux 主机，确认串口设备（通常为 `/dev/ttyACM0`）。
2. 编辑 [server/docker-compose.yml](server/docker-compose.yml)，按需开启串口映射（二选一）：

```yaml
    # 方式 A：直通固定串口
    devices:
      - /dev/ttyACM0:/dev/ttyACM0

    # 方式 B：支持运行期 USB Hub 热插拔多块桥接器（166=ttyACM, 188=ttyUSB）
    # device_cgroup_rules:
    #   - "c 166:* rmw"
    #   - "c 188:* rmw"
    # volumes:
    #   - /dev:/dev
```

> 容器默认时区为 `Asia/Shanghai`（可通过环境变量 `TZ` / `SMS_HUB_TIMEZONE` 或 `server/.env` 修改，也可配置 `TZ=localtime` 并挂载宿主机 `/etc/localtime`）；入口脚本会自动同步容器内时区并探测映射串口的宿主机 GID 赋予运行账户访问权限，数据持久化在 `./data:/data`。

3. 启动服务：

```bash
cd server
docker compose up -d

# 或使用本地源码构建：
docker compose -f docker-compose.build.yml up -d --build
```

访问 <http://localhost:8080> 打开管理台。

### 方式二：Windows / Linux 原生运行（零 CGO）

服务端为纯 Go 实现（`CGO_ENABLED=0`），可在 Windows 与 Linux 上直接单二进制运行：

```bash
# 1. 构建前端静态资源（首次或修改前端后执行）
cd server/web
npm ci && npm run build

# 2. 启动 Go 服务端（自动扫描所有 COM* / ttyACM* 桥接器）
cd ../api
go run ./cmd/smshub
```

浏览器打开 <http://localhost:8080>，进入 **终端与桥接** 页面即可看到自动发现的桥接器与在线槽位；也可随时点击「重扫串口」触发发现。

---

## 硬件方案（接线 · v2.2 底板 · 3D 外壳）

### 方案 A：使用开源 v2.2 纯直插双槽载板 + 3D 打印外壳（推荐）

仓库在 [hardware/dual_ml307r_carrier/](hardware/dual_ml307r_carrier/README.md) 提供了完整的 **100% 直插（THT）双轨隔离供电底板（`92 × 62 mm`）** 与配套 **3D 打印外壳**，全部经过 DRC 与实物装配校验：

- **PCB 工程与制造文件**：嘉立创EDA专业版原生工程（`smshub_dual_ml307r_v22_native.epro2`）、最新 Gerber 压缩包（`gerber_jlcpcb.zip`）、`1:1` A4 实物比对图与完整立创商城 BOM，详见 [hardware/dual_ml307r_carrier/README.md](hardware/dual_ml307r_carrier/README.md)。
- **3D 打印外壳**：位于 [hardware/dual_ml307r_carrier/enclosure/](hardware/dual_ml307r_carrier/enclosure/README.md)，提供 `STEP`、`STL`、`3MF`、`GLB` 与参数化源码。

| PCB 布局预览 | 3D 外壳预览 | 实物参考 |
| :---: | :---: | :---: |
| <img src="hardware/dual_ml307r_carrier/pcb_layout_preview.png" width="260" alt="v2.2 双槽载板 PCB 预览" /> | <img src="hardware/dual_ml307r_carrier/enclosure/enclosure_front_iso.png" width="260" alt="3D 打印外壳渲染" /> | <img src="assets/photo.png" width="180" alt="ESP32-C3 与蜂窝模组实物" /> |

### 方案 B：杜邦线 DIY 双槽位接线

引脚定义位于 [code/bridge_protocol.h](code/bridge_protocol.h)，**Slot 1 与旧版单模组接线 100% 兼容**：

| 槽位 | ESP32-C3 引脚 | ML307 模组 | 用途 |
| --- | --- | --- | --- |
| **Slot 1（兼容旧接线）** | `GPIO3` (UART1 TX) | `RX` | 向模组 #1 发送 AT 指令 |
| **Slot 1（兼容旧接线）** | `GPIO4` (UART1 RX) | `TX` | 接收模组 #1 响应与 URC |
| **Slot 1（兼容旧接线）** | `GPIO5` | `EN` | 模组 #1 独立供电开关 / 硬重启 |
| **Slot 2（可选扩展）** | `GPIO6` (UART0 TX) | `RX` | 向模组 #2 发送 AT 指令 |
| **Slot 2（可选扩展）** | `GPIO7` (UART0 RX) | `TX` | 接收模组 #2 响应与 URC |
| **Slot 2（可选扩展）** | `GPIO10` | `EN` | 模组 #2 独立供电开关 / 硬重启 |
| 公共供电 | `GND` | `GND` | **必须可靠共地** |
| 公共供电 | 外接独立 `5V / 3A` | `VCC` | 模组供电（双模组发射峰值电流可达 2A+） |

> 接入双模组或多块桥接板时，务必使用**带外接供电的 USB Hub** 或独立 `5V` 电源为模组供电，防止电脑 USB 单口限流导致模组射频发射瞬间掉电重启。

---

## 固件编译与烧录

透明桥固件位于 [code/](code/) 目录（当前版本 `2.2.4-usb-bridge`），**零第三方库依赖**，仅需官方 Arduino ESP32 核心：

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

如使用 Arduino IDE：安装 `esp32 by Espressif Systems`，开发板选 `ESP32C3 Dev Module`（或 `MakerGO ESP32 C3 SuperMini`），开启 **USB CDC On Boot = Enabled**，打开 [code/code.ino](code/code.ino) 直接上传。

> 运行 SMS Hub 期间请勿再用串口监视器占用同一 `COM` / `/dev/ttyACM` 端口。

---

## 核心功能指南

### 双槽短信中心

- **双槽严格隔离**：按 `deviceId + sender` 独立归组会话（例如两个卡槽同时收到 `10086` 短信会拆分为两条独立会话），列表行、会话顶栏与回复栏均显式标明目标槽位与本机号码，避免跨槽错发。
- **草稿保护与安全清理**：草稿提升至应用会话层，切换会话、刷新列表、跨页面核对设备信息或遇到 HTTP 503 发送失败均保留原草稿，仅在服务端确认 2xx 后清空已发送文本；主动锁定会话或 `401` 过期时统一清空所有会话草稿与发短信抽屉的收件号码/正文。
- **编码与条数精确对齐**：前端 [smsEncoding.ts](server/web/src/utils/smsEncoding.ts) 与后端 [pdu.go](server/api/internal/pdu/pdu.go) 共用一致的 GSM-7（含 10 个 2 单元扩展字符与跨段 `0x1B` 边界保护）与 UCS-2（UTF-16 代理对边界）算法，快捷回复与发短信抽屉实时显示字数、编码单元与分片条数，提交原文不裁剪尾随空格。

### 电话、Wi-Fi Calling 与 USSD

- **3GPP Wi-Fi Calling（VoWiFi）**：纯 Go 实现 IKEv2/EAP-AKA 双向鉴权、IPSec ESP 隧道（支持标准 UDP 500→4500 与外层 SOCKS5 UDP 代理）与 SIP/RTP（AMR-WB / AMR / PCMU）引擎；即使在海外无蜂窝信号环境或使用无语音版数传模组（如 `ML307R-DC`），也可通过浏览器 WebAudio 完成双向语音通话与 SMS over IP 收发。
- **交互式 USSD**：支持在拨号页直接发送 USSD 查询码（查话费、套餐与余额）并展示运营商会话返回。

### eSIM 管理与周期保活

- **日常管理（全平台纯 Go 原生）**：读取 EID、`EUICCInfo2` 芯片剩余容量、同步 Profile 列表、启用/切换与删除停用 Profile 均通过串口 APDU 完成，Windows 与 Linux 开箱即用。
- **下载新 Profile（`lpac`）**：
  - Docker 镜像已内置 `lpac v2.2.1`；
  - Linux 原生可在 `server/` 执行 `mise run lpac:install`；
  - Windows 原生将 `lpac.exe` 放入 `server/tools/lpac/lpac.exe` 或配置 `LPAC_PATH`（默认使用 `winhttp` 后端）。
- **号码台账与保活月历**：可为每张 Profile 单独维护本机号码与自定义 SMSC；支持设置周期性**充值提醒**、**短信保活**与**蜂窝流量保活**（自动记录原 ICCID → 切至目标 Profile → 等待注册 → 执行保活动作 → 切回原 Profile → 推送执行通知）。

### Hermes 联动与 MCP 服务

在 **Hermes 联动** 页面可一站式完成出站推送与入站 AI 控制配置，无需重启服务：

- **出站推送（可插拔 Provider 架构）**：内置 **Hermes Agent** Webhook 网关（支持转发至 QQBot 等终端），请求自动携带 `X-Gitlab-Token`、`X-Hub-Signature-256`、`X-Webhook-Signature` 鉴权头；支持多服务、多推送渠道、自定义消息模板与结构化路由规则（字段间 AND、关键词间 OR）。
- **入站 MCP 服务（`/mcp`，Streamable HTTP）**：支持在页面热开关 MCP、单独控制写操作权限与一键轮换 Bearer Token，开放 **11 项工具**：
  - **只读查询（7 项）**：`get_overview`、`list_devices`、`search_sms`、`list_esim_profiles`、`list_esim_subscriptions`、`list_calls`、`get_command_status`
  - **远程写操作（4 项，需额外开启写权限）**：`send_sms`、`switch_esim_profile`、`refresh_device_status`、`send_ussd`
- **安全脱敏接入指南**：自动生成 `~/.hermes/config.yaml`、CLI 快捷订阅命令与 `SKILL.md` 规范；YAML 预览默认脱敏为 `Bearer <MCP_TOKEN>`（与上方 Token 显示开关联动），并提供**复制脱敏示例**与**复制含真实凭据的配置**两项独立操作。

### 诊断、日志与审计排障链路

**诊断与审计** 收敛为 **设备诊断｜运行日志｜操作审计** 三视图，完整串起「选定槽位 → 执行诊断 → 查看命令结果 → 追查日志/审计 → 返回原命令」闭环：

- **设备诊断**：2×2 快捷诊断（固件/信号/SIM/网络）+ 可折叠高级诊断（网络 Ping、自定义 AT 与预设）+ 单槽硬件复位与独立电源控制；离线槽位预入队开关在切槽时自动重置，高风险操作确认框显式绑定目标设备名、槽号、在线状态与执行时机。
- **命令结果与历史**：右侧「命令结果」明确区分 `本次命令` 与 `历史回放`，按成功/失败/超时准确渲染空态，失败与超时可直接点击「查看相关日志」或「查看操作审计」。
- **上下文透传**：进入运行日志自动带入槽位范围与命令前后 5 分钟时间窗口，进入操作审计自动按 `commandId` 精确定位，并支持一键「返回原命令」。

### 数据备份与跨机热迁移

在侧栏 **系统与运维 → 备份与迁移** 提供两种零停机备份方案：

- **JSON 迁移包（推荐）**：跨 Windows / Linux / Docker 通用，可选是否包含日志与审计；在新电脑上传后先本地预检清单，支持「完整迁移」或「仅恢复配置与台账」，单事务原子写入 SQLite 与内存并立即热生效。
- **SQLite 单文件快照（`.db`）**：通过 `VACUUM INTO` 生成无 WAL 残留的干净单库文件，可直接替换新机的 `server/data/smshub.db`。

---

## 配置参考与 CI/CD

### 服务端环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `SMS_HUB_API_ADDR` | `:8080` | HTTP API 与 Web 管理台监听地址 |
| `SMS_HUB_DB_PATH` | `server/data/smshub.db`（Docker 为 `/data/smshub.db`） | SQLite 数据库文件路径 |
| `SMS_HUB_WEB_DIR` | 自动探测（Docker 为 `/app/web`） | 前端静态资源目录 |
| `SMS_HUB_SERIAL_PORTS` | `auto` | 串口策略：`auto` 自动扫描，`off`/`none` 禁用，或逗号分隔端口（如 `COM4,COM5` / `/dev/ttyACM0`） |
| `SMS_HUB_PUBLIC_BASE_URL` | 空（自动推导） | 反向代理或外部接入时使用的对外公开地址 |
| `SMS_HUB_ADMIN_TOKEN` | 空 | 可选管理台与 `/api/admin/*` 访问令牌；配置后启用 Bearer 与 `HttpOnly; SameSite=Strict` 会话鉴权 |
| `SMS_HUB_CORS_ORIGINS` | 空（严格同源） | 允许跨域访问的额外 Origin 列表（逗号分隔） |
| `SMS_HUB_SERIAL_GID` | 自动探测 | Docker 容器运行账户额外加入的宿主机串口组 GID |
| `LPAC_PATH` | 自动探测 | `lpac` / `lpac.exe` 可执行文件路径 |
| `LPAC_HTTP` | Linux 为 `curl`，Windows 为 `winhttp` | `lpac` HTTP 传输后端 |
| `SMS_HUB_TIMEZONE` / `TZ` | `Asia/Shanghai` | 容器与服务端时区（支持标准 IANA 时区名如 `Asia/Shanghai`、`Pacific/Auckland`、`UTC`，或 `localtime` 跟随宿主机 `/etc/localtime`），用于通知、统计、保号调度及管理台顶栏实时时钟 |
| `SMS_HUB_MCP_TOKEN` | 空 | 可选初始 MCP Bearer Token（也可在 Web「Hermes 联动」页直接热开启与生成） |
| `SMS_HUB_MCP_ALLOW_WRITE` | `false` | 可选初始 MCP 写操作权限开关 |

### GitHub Actions 自动化流水线

- **[Full-Stack CI](.github/workflows/build.yml)**：推送或 PR 时自动执行 Go 格式化/静态检查/竞态单测（`gofmt` / `go vet` / `go test -race`）、Web 前端类型检查与构建（`npm run build`）及 ESP32-C3 固件编译校验。
- **[Build and Publish Docker Image](.github/workflows/docker-image.yml)**：当 `server/**` 或工作流更新并推送到 `master`/`main` 或发布 Release 时，自动构建并推送 `linux/amd64` + `linux/arm64` 多架构镜像至 GHCR（如配置了 `DOCKERHUB_USERNAME` 与 `DOCKERHUB_TOKEN` Secret，也会同步镜像到 Docker Hub）。

---

## 项目目录与本地开发

```text
sms_forwarding/
├── .github/workflows/            Full-Stack CI 与多架构 Docker 镜像自动发布流水线
├── code/                         ESP32-C3 USB 双路串口透明桥固件（v2.2.4，零外部依赖）
│   ├── code.ino                  USB CDC <-> 双硬件 UART 非阻塞多路复用主程序
│   ├── bridge_protocol.h         Mux Protocol v1 帧格式、CRC16 与双槽位引脚定义
│   └── firmware_version.*        桥接固件版本定义
├── hardware/
│   └── dual_ml307r_carrier/      v2.2 嘉立创EDA原生底板工程、Gerber、BOM 与 3D 打印外壳
├── server/
│   ├── api/                      纯 Go 服务端（CGO_ENABLED=0）
│   │   ├── cmd/smshub/           服务主入口与健康检查
│   │   └── internal/
│   │       ├── serialmux/        Win32 Overlapped / Linux Termios 串口发现与帧复用
│   │       ├── modem/            ML307 AT 会话状态机、离线短信拉取与多模组管理器
│   │       ├── pdu/              纯 Go GSM-7 / UCS-2 / UDH 长短信 PDU 编解码
│   │       ├── smsc/             号码清洗与三层 SMSC（含全球 MCC/MNC 字典）解析器
│   │       ├── esim/             纯 Go SGP.22 BER-TLV 与 AT+CSIM/CGLA eUICC 客户端
│   │       ├── vowifi/           纯 Go 3GPP VoWiFi（IKEv2/IPSec/SIP/RTP）与音频桥
│   │       ├── lpa/              跨平台 lpac stdio APDU 下载器
│   │       ├── mcpserver/        Streamable HTTP MCP 工具服务（11 项工具）
│   │       ├── notify/           可插拔通知 Provider 注册表与 Hermes Agent 客户端
│   │       ├── httpapi/          REST / WebSocket 实时事件与语音流接口、静态前端托管
│   │       └── store/            SQLite 持久化、热备份迁移与保号调度
│   ├── web/                      Vue 3 + TypeScript + Vite 响应式 V2 管理台
│   ├── docker-compose.yml        GHCR 预构建多架构镜像部署配置
│   └── docker-compose.build.yml  本地源码构建部署配置
├── scripts/                      固件与镜像辅助脚本
└── LICENSE                       MIT License
```

### 本地校验命令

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

也可在 `server/` 目录直接运行 `mise run check`。

---

## 故障排查

- **插入 ESP32-C3 后管理台未识别桥接器**：
  1. 确认烧录时已开启 `CDCOnBoot=cdc`，且使用的是数据线而非纯充电线。
  2. 确认串口监视器或其他程序未占用同一 `COM` / `/dev/ttyACM` 端口。
  3. Linux 原生运行请确认用户在 `dialout`（或 `uucp`）组；Docker 运行请确认已在 `docker-compose.yml` 映射对应串口或启用 `device_cgroup_rules`。
- **桥接器在线，但某个槽位未出现或离线**：
  1. 未接模组的空闲槽位会自动静默忽略，属正常现象。
  2. 已接模组但未响应 `AT` 时，请核对 `TX/RX` 交叉连接、共地、`EN` 引脚（Slot 1 `GPIO5` / Slot 2 `GPIO10`）以及 5V 外接供电电流是否充足。
- **海外漫游卡发短信报 `+CMS ERROR`**：
  1. 在 **诊断与审计 → 操作审计** 或发短信结果区查看底层错误码（如 `CMS 330` 未知 SMSC、`CMS 500` 运营商拒绝或欠费）。
  2. 在 **eSIM 与保号 → 号码台账** 为对应 Profile 填写自定义 `SMSC`（如 `+12063130004`）保存后重试。

---

## 安全说明

- 管理 API 默认仅放行同源浏览器请求（拒绝跨站 `Origin`）；部署到局域网/公网时务必配置 `SMS_HUB_ADMIN_TOKEN` 并置于 HTTPS 反向代理之后，切勿无鉴权直接暴露 `:8080`。
- 通知服务 Webhook Secret 与 MCP Token 在界面与审计摘要中默认脱敏；**备份与迁移**导出的 JSON 与 `.db` 文件包含明文凭据，请勿上传至公开网盘，迁移后及时清理临时副本。
- 共享管理终端上主动点击「锁定会话」或会话 `401` 过期时，前端会自动清空所有快捷回复草稿以及发短信抽屉中的收件号码与正文。

---

## 能力边界与已知限制

- 蜂窝原生语音拨号依赖模组语音硬件（如 `ML307R-DL`）；对于数传模组（如 `ML307R-DC`），可使用内置 **3GPP Wi-Fi Calling (VoWiFi)** 通道完成电脑端浏览器双向通话与漫游无信号收发短信（需运营商支持 VoWiFi，部分运营商首次激活需完成 E911/TS.43 登记，且跨区卡可能需配置支持 UDP 的 SOCKS5 代理）。
- 固件与 AT 状态机主要针对 ESP32-C3 原生 USB CDC 与中移物联 ML307A / ML307R 系列验证；接入其他品牌 4G 模组可能需按手册微调专用 AT 指令（如 `AT+MPING`）。

---

## 许可证

本项目基于 [chenxuuu/sms_forwarding](https://github.com/chenxuuu/sms_forwarding) 演进，采用 [MIT License](LICENSE)。
