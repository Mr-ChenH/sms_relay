#include "bridge_protocol.h"
#include "firmware_version.h"
#include <driver/gpio.h>
#include <esp_idf_version.h>
#include <esp_log.h>
#include <esp_mac.h>
#include <esp_task_wdt.h>
#include <nvs.h>
#include <nvs_flash.h>
#include <string.h>

// 兼容不同 Arduino-ESP32 板型配置（CDCOnBoot 开启或关闭时均确保 USB 走内置 HWCDC，双硬件 UART 独立驱动模组）
#if ARDUINO_USB_CDC_ON_BOOT
  #define USB_HOST_SERIAL Serial
  #define MODEM_UART_SLOT0 Serial1
  #define MODEM_UART_SLOT1 Serial0
#else
  #include "HWCDC.h"
  #if !defined(NO_GLOBAL_INSTANCES) && !defined(NO_GLOBAL_USBSERIAL)
    #define USB_HOST_SERIAL USBSerial
  #else
    static HWCDC USBHostCDC;
    #define USB_HOST_SERIAL USBHostCDC
  #endif
  #define MODEM_UART_SLOT0 Serial1
  #define MODEM_UART_SLOT1 Serial
#endif

struct ModemSlot {
  uint8_t channel;
  HardwareSerial* uart;
  int rxPin;
  int txPin;
  int enPin;
  uint32_t baud;
  bool desiredPowerOn;
  bool parkedIdle;
  bool enLevelHigh;
  bool uartAttached;
  bool resetActive;
  bool uartPendingAttach;
  unsigned long resetReleaseAt;
  unsigned long uartAttachAt;
  uint8_t batchBuf[MUX_UART_CHUNK];
  uint16_t batchLen;
  uint32_t batchFirstByteUs;
};

// 默认初始化 desiredPowerOn = false（故障安全关断），仅在 NVS 确认首次出厂或读取到有效开启位时才置为 true
static ModemSlot slots[MUX_SLOT_COUNT] = {
  {MUX_CH_SLOT0, &MODEM_UART_SLOT0, SLOT0_RX_PIN, SLOT0_TX_PIN, SLOT0_EN_PIN, DEFAULT_MODEM_BAUD, false, false, false, false, false, false, 0, 0, {}, 0, 0},
  {MUX_CH_SLOT1, &MODEM_UART_SLOT1, SLOT1_RX_PIN, SLOT1_TX_PIN, SLOT1_EN_PIN, DEFAULT_MODEM_BAUD, false, false, false, false, false, false, 0, 0, {}, 0, 0},
};

static char bridgeId[24] = "c3-unknown";
static bool hostActive = false;
static bool modemRailPresent = false;
static uint8_t railOffStreak = 0;
static uint8_t railOnStreak = 0;
static unsigned long lastRailCheckMs = 0;
static unsigned long lastHostSeenAt = 0;
static unsigned long ledOffAt = 0;

static const uint32_t RAIL_OFF_MV_THRESHOLD = 1150U;  // R12=10k 下拉对抗内部 ~45k 上拉约 600mV (<850mV)
static const uint32_t RAIL_ON_MV_THRESHOLD  = 1650U;  // MODEM_5V>=4.2V 分压 >2100mV，裸线悬空上拉 ~3300mV
static const uint8_t  RAIL_OFF_REQUIRED_STREAK = 2U;
static const uint8_t  RAIL_ON_REQUIRED_STREAK  = 3U;
static const unsigned long RAIL_SAMPLE_INTERVAL_MS = 5UL;

static const unsigned long HOST_ACTIVE_TIMEOUT_MS = 15000UL;
static const unsigned long RX_PARTIAL_FRAME_TIMEOUT_MS = 200UL;
static const uint32_t UART_COALESCE_US = 1500U;
static const uint32_t WDT_TIMEOUT_SEC = 8U;

// NVS 持久化每槽手动开关意图（跨 ESP32-C3 自身复位/掉电重启保持关机，首次拉高 EN 前恢复）
// 注意：严禁在页耗尽或版本异常时自动擦除默认 NVS 分区（否则会丢失既有手动关机记录），任何读取/初始化异常均采用故障安全关断（双槽关闭）
static const char* NVS_NS_SMSHUB = "smshub";
static const char* NVS_KEY_SLOT_MASK = "slot_mask";
static const uint8_t SLOT_NVS_MAGIC_MASK = 0xFCU;
static const uint8_t SLOT_NVS_MAGIC_VAL  = 0xA0U;  // 高 6 位校验标记，兼容旧版纯 0x00..0x03
static bool nvsReady = false;
static bool persistedValid = false;
static uint8_t persistedSlotMask = 0x00U;

static uint8_t currentDesiredSlotMask() {
  uint8_t mask = 0;
  for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
    if (slots[i].desiredPowerOn) {
      mask |= static_cast<uint8_t>(1U << i);
    }
  }
  return mask;
}

static void applyFailSafeSlotsOff() {
  for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
    slots[i].desiredPowerOn = false;
  }
}

static void initAndLoadSlotStateFromNvs() {
  applyFailSafeSlotsOff();
  nvsReady = false;
  persistedValid = false;

  // 不调用 nvs_flash_erase()：若遇到 ESP_ERR_NVS_NO_FREE_PAGES / ESP_ERR_NVS_NEW_VERSION_FOUND 等异常，
  // 保留分区原状并将双槽保持安全关闭，绝不因异常回退为默认开启
  esp_err_t initErr = nvs_flash_init();
  if (initErr != ESP_OK) {
    return;
  }

  nvs_handle_t handle = 0;
  esp_err_t openErr = nvs_open(NVS_NS_SMSHUB, NVS_READWRITE, &handle);
  if (openErr != ESP_OK) {
    return;
  }
  nvsReady = true;

  uint8_t raw = 0;
  esp_err_t getErr = nvs_get_u8(handle, NVS_KEY_SLOT_MASK, &raw);
  if (getErr == ESP_OK) {
    const uint8_t hi = static_cast<uint8_t>(raw & SLOT_NVS_MAGIC_MASK);
    if (hi == SLOT_NVS_MAGIC_VAL || hi == 0x00U) {
      persistedSlotMask = static_cast<uint8_t>(raw & 0x03U);
      persistedValid = true;
      for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
        slots[i].desiredPowerOn = ((persistedSlotMask & (1U << i)) != 0U);
      }
    } else {
      // 存储字节校验位损坏：按读取异常处理，保持双槽关闭
      applyFailSafeSlotsOff();
    }
    nvs_close(handle);
    return;
  }

  if (getErr == ESP_ERR_NVS_NOT_FOUND) {
    // 明确区分首次使用：尚无记录时写入初始双槽开启状态 (0xA3)；仅当首次写入并提交成功时开启双槽
    const uint8_t defaultMask = 0x03U;
    const uint8_t encoded = static_cast<uint8_t>(SLOT_NVS_MAGIC_VAL | defaultMask);
    esp_err_t setErr = nvs_set_u8(handle, NVS_KEY_SLOT_MASK, encoded);
    esp_err_t commitErr = (setErr == ESP_OK) ? nvs_commit(handle) : setErr;
    nvs_close(handle);
    if (setErr == ESP_OK && commitErr == ESP_OK) {
      persistedSlotMask = defaultMask;
      persistedValid = true;
      for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
        slots[i].desiredPowerOn = true;
      }
    } else {
      nvsReady = false;
      applyFailSafeSlotsOff();
    }
    return;
  }

  // 其他已有状态读取异常（如 Flash 读取/CRC 错误）：保持双槽安全关闭
  nvs_close(handle);
  applyFailSafeSlotsOff();
}

static bool persistDesiredSlotState() {
  if (!nvsReady) return false;
  const uint8_t mask = currentDesiredSlotMask();
  if (persistedValid && mask == persistedSlotMask) {
    return true;
  }

  nvs_handle_t handle = 0;
  if (nvs_open(NVS_NS_SMSHUB, NVS_READWRITE, &handle) != ESP_OK) {
    return false;
  }
  const uint8_t encoded = static_cast<uint8_t>(SLOT_NVS_MAGIC_VAL | (mask & 0x03U));
  esp_err_t setErr = nvs_set_u8(handle, NVS_KEY_SLOT_MASK, encoded);
  esp_err_t commitErr = (setErr == ESP_OK) ? nvs_commit(handle) : setErr;
  nvs_close(handle);
  if (setErr == ESP_OK && commitErr == ESP_OK) {
    persistedSlotMask = mask;
    persistedValid = true;
    return true;
  }
  return false;
}

// 滑动窗口式无损接收缓冲区與单次原子发送缓冲区
static uint8_t rxRaw[MUX_MAX_FRAME];
static uint16_t rxRawLen = 0;
static unsigned long rxFrameStartMs = 0;
static uint8_t txFrameBuf[MUX_MAX_FRAME];

static void pulseActivityLed() {
  digitalWrite(LED_BUILTIN, LOW);  // SuperMini 板载 LED 低电平点亮
  ledOffAt = millis() + 15;
}

static void initBridgeId() {
  uint8_t mac[6] = {};
  if (esp_read_mac(mac, ESP_MAC_WIFI_STA) == ESP_OK) {
    snprintf(bridgeId, sizeof(bridgeId), "c3-%02x%02x%02x%02x%02x%02x",
             mac[0], mac[1], mac[2], mac[3], mac[4], mac[5]);
  }
}

static void initWatchdog() {
#if ESP_IDF_VERSION >= ESP_IDF_VERSION_VAL(5, 0, 0)
  esp_task_wdt_config_t wdtCfg = {
    .timeout_ms = WDT_TIMEOUT_SEC * 1000U,
    .idle_core_mask = (1U << portNUM_PROCESSORS) - 1U,
    .trigger_panic = true,
  };
  if (esp_task_wdt_reconfigure(&wdtCfg) != ESP_OK) {
    esp_task_wdt_init(&wdtCfg);
  }
#else
  esp_task_wdt_init(WDT_TIMEOUT_SEC, true);
#endif
  esp_task_wdt_add(NULL);
}

static ModemSlot* findSlot(uint8_t channel) {
  for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
    if (slots[i].channel == channel) return &slots[i];
  }
  return nullptr;
}

static void detachSlotUart(ModemSlot* slot, bool driveTxLow) {
  if (slot->uartAttached) {
    slot->uart->end();
    slot->uartAttached = false;
  }
  slot->batchLen = 0;
  if (driveTxLow) {
    pinMode(slot->txPin, OUTPUT);
    digitalWrite(slot->txPin, LOW);  // 防止 3.3V TX 倒灌进关机/复位态 ML307 VDD_EXT
  } else {
    pinMode(slot->txPin, INPUT);
  }
  pinMode(slot->rxPin, INPUT_PULLDOWN);
}

// 单次连续缓冲原子写出，避免分次 write 超时产生半截残帧破坏宿主机分帧状态机
static bool sendFrame(uint8_t channel, uint8_t type, const uint8_t* payload, uint16_t length, bool waitSpace) {
  if (length > MUX_MAX_PAYLOAD) return false;
  const size_t totalLen = 6U + static_cast<size_t>(length) + 2U;

  int writable = USB_HOST_SERIAL.availableForWrite();
  if (writable < static_cast<int>(totalLen)) {
    if (!waitSpace) {
      return false;
    }
    unsigned long waitStart = millis();
    while (USB_HOST_SERIAL.availableForWrite() < static_cast<int>(totalLen)) {
      if ((millis() - waitStart) >= 6UL) {
        return false;
      }
      delayMicroseconds(100);
    }
  }

  txFrameBuf[0] = MUX_MAGIC_0;
  txFrameBuf[1] = MUX_MAGIC_1;
  txFrameBuf[2] = channel;
  txFrameBuf[3] = type;
  txFrameBuf[4] = static_cast<uint8_t>(length & 0xFF);
  txFrameBuf[5] = static_cast<uint8_t>((length >> 8) & 0xFF);
  if (length > 0 && payload != nullptr) {
    memcpy(&txFrameBuf[6], payload, length);
  }
  uint16_t crc = muxCrc16Update(0xFFFF, &txFrameBuf[2], 4U + static_cast<size_t>(length));
  txFrameBuf[6U + length] = static_cast<uint8_t>(crc & 0xFF);
  txFrameBuf[7U + length] = static_cast<uint8_t>((crc >> 8) & 0xFF);

  size_t written = USB_HOST_SERIAL.write(txFrameBuf, totalLen);
  return written == totalLen;
}

static void handleControlFrame(uint8_t type, const uint8_t* payload, uint16_t length) {
  switch (type) {
    case MUX_TYPE_HELLO: {
      char resp[256];
      int n = snprintf(resp, sizeof(resp),
                       "{\"bridgeId\":\"%s\",\"proto\":%u,\"fw\":\"%s\",\"slots\":%u,\"railOk\":%s,\"slotDesired\":[%s,%s],\"uptimeMs\":%lu,\"freeHeap\":%lu}",
                       bridgeId,
                       static_cast<unsigned>(MUX_PROTO_VER),
                       SMSHUB_FIRMWARE_VERSION,
                       static_cast<unsigned>(MUX_SLOT_COUNT),
                       modemRailPresent ? "true" : "false",
                       slots[0].desiredPowerOn ? "true" : "false",
                       slots[1].desiredPowerOn ? "true" : "false",
                       static_cast<unsigned long>(millis()),
                       static_cast<unsigned long>(ESP.getFreeHeap()));
      if (n > 0) {
        sendFrame(MUX_CH_CONTROL, MUX_TYPE_HELLO_ACK,
                  reinterpret_cast<const uint8_t*>(resp),
                  static_cast<uint16_t>(n < static_cast<int>(sizeof(resp)) ? n : sizeof(resp) - 1),
                  true);
      }
      break;
    }

    case MUX_TYPE_PING: {
      sendFrame(MUX_CH_CONTROL, MUX_TYPE_PONG, payload, length, true);
      break;
    }

    case MUX_TYPE_SLOT_POWER: {
      uint8_t ack[3] = {0, 0, POWER_STATUS_INVALID};
      if (length >= 2) {
        uint8_t slotCh = payload[0];
        uint8_t action = payload[1];
        ack[0] = slotCh;
        ack[1] = action;
        ModemSlot* slot = findSlot(slotCh);
        if (slot != nullptr) {
          uint16_t holdLowMs = 1200;
          if (length >= 4) {
            holdLowMs = static_cast<uint16_t>(payload[2]) | (static_cast<uint16_t>(payload[3]) << 8);
            if (holdLowMs < 100 || holdLowMs > 10000) holdLowMs = 1200;
          }
          if (action == POWER_ACTION_OFF) {
            // 无论 NVS 是否可写，均立即拉低 EN/TX 确保当下物理关断；若 NVS 提交失败，明确回传 POWER_STATUS_NVS_FAIL
            slot->desiredPowerOn = false;
            slot->parkedIdle = false;
            slot->resetActive = false;
            slot->uartPendingAttach = false;
            slot->enLevelHigh = false;
            detachSlotUart(slot, true);
            digitalWrite(slot->enPin, LOW);
            ack[2] = persistDesiredSlotState() ? POWER_STATUS_OK : POWER_STATUS_NVS_FAIL;
          } else if (action == POWER_ACTION_PARK) {
            // 空槽物理归零：拉低引脚且复电时不自动拉高，但不置为手动关机（允许 Rescan/重连重新探测）
            if (slot->desiredPowerOn) {
              slot->parkedIdle = true;
            }
            slot->resetActive = false;
            slot->uartPendingAttach = false;
            slot->enLevelHigh = false;
            detachSlotUart(slot, true);
            digitalWrite(slot->enPin, LOW);
            ack[2] = POWER_STATUS_OK;
          } else if (action == POWER_ACTION_ON) {
            if (!modemRailPresent) {
              // J1 MODEM_5V 未供电：保持引脚拉低并返回 POWER_STATUS_NO_RAIL，不覆盖关机意图
              slot->resetActive = false;
              slot->uartPendingAttach = false;
              slot->enLevelHigh = false;
              detachSlotUart(slot, true);
              digitalWrite(slot->enPin, LOW);
              ack[2] = POWER_STATUS_NO_RAIL;
            } else {
              slot->desiredPowerOn = true;
              slot->parkedIdle = false;
              slot->resetActive = false;
              if (!slot->enLevelHigh) {
                slot->enLevelHigh = true;
                detachSlotUart(slot, false);
                digitalWrite(slot->enPin, HIGH);
                slot->uartPendingAttach = true;
                slot->uartAttachAt = millis() + 600;
              } else if (!slot->uartAttached && !slot->uartPendingAttach) {
                slot->uartPendingAttach = true;
                slot->uartAttachAt = millis() + 600;
              }
              ack[2] = persistDesiredSlotState() ? POWER_STATUS_OK : POWER_STATUS_NVS_FAIL;
            }
          } else if (action == POWER_ACTION_RESET) {
            if (!modemRailPresent) {
              // J1 MODEM_5V 未供电：无法执行硬件复位，保持引脚拉低并返回 POWER_STATUS_NO_RAIL
              slot->resetActive = false;
              slot->uartPendingAttach = false;
              slot->enLevelHigh = false;
              detachSlotUart(slot, true);
              digitalWrite(slot->enPin, LOW);
              ack[2] = POWER_STATUS_NO_RAIL;
            } else if (!slot->desiredPowerOn) {
              // 槽位已被手动 PowerOff：拒绝自动复位拉起（须显式发送 PowerOn 才可解除关机态）
              slot->resetActive = false;
              slot->uartPendingAttach = false;
              slot->enLevelHigh = false;
              detachSlotUart(slot, true);
              digitalWrite(slot->enPin, LOW);
              ack[2] = POWER_STATUS_SLOT_OFF;
            } else {
              slot->parkedIdle = false;
              slot->enLevelHigh = false;
              slot->uartPendingAttach = false;
              detachSlotUart(slot, true);
              digitalWrite(slot->enPin, LOW);
              slot->resetActive = true;
              slot->resetReleaseAt = millis() + holdLowMs;
              ack[2] = POWER_STATUS_OK;
            }
          }
        }
      }
      sendFrame(MUX_CH_CONTROL, MUX_TYPE_SLOT_POWER_ACK, ack, sizeof(ack), true);
      break;
    }

    case MUX_TYPE_UART_CONFIG: {
      uint8_t ack[2] = {0, 1};
      if (length >= 6) {
        uint8_t slotCh = payload[0];
        uint8_t flags = payload[1];
        uint32_t baud = static_cast<uint32_t>(payload[2]) |
                        (static_cast<uint32_t>(payload[3]) << 8) |
                        (static_cast<uint32_t>(payload[4]) << 16) |
                        (static_cast<uint32_t>(payload[5]) << 24);
        ack[0] = slotCh;
        ModemSlot* slot = findSlot(slotCh);
        if (slot != nullptr) {
          if (baud >= 9600 && baud <= 921600 && baud != slot->baud) {
            slot->baud = baud;
            if (slot->uartAttached) {
              slot->uart->updateBaudRate(baud);
            }
          }
          if (flags & 0x01) {
            slot->batchLen = 0;
            if (slot->uartAttached) {
              while (slot->uart->available() > 0) {
                slot->uart->read();
              }
            }
          }
          ack[1] = 0;
        }
      }
      sendFrame(MUX_CH_CONTROL, MUX_TYPE_UART_CONFIG_ACK, ack, sizeof(ack), true);
      break;
    }

    default: {
      const char msg[] = "unsupported control frame";
      sendFrame(MUX_CH_CONTROL, MUX_TYPE_ERROR, reinterpret_cast<const uint8_t*>(msg), sizeof(msg) - 1, true);
      break;
    }
  }
}

static void dispatchFrame(uint8_t channel, uint8_t type, const uint8_t* payload, uint16_t length) {
  hostActive = true;
  lastHostSeenAt = millis();
  pulseActivityLed();

  if (channel == MUX_CH_CONTROL) {
    handleControlFrame(type, payload, length);
    return;
  }

  ModemSlot* slot = findSlot(channel);
  if (slot != nullptr && type == MUX_TYPE_UART_DATA && length > 0 && slot->uartAttached && !slot->resetActive && !slot->uartPendingAttach && slot->enLevelHigh) {
    slot->uart->write(payload, length);
  }
}

static void feedRxByte(uint8_t byte);

// 当帧头非法或 CRC 失败时，从 rxRaw[1..] 向后滑动重扫下一个 0xA5，绝不吞掉已缓冲的真实帧起始字节
static void resyncRxBuffer() {
  if (rxRawLen <= 1) {
    rxRawLen = 0;
    return;
  }
  uint8_t tail[MUX_MAX_FRAME];
  uint16_t tailLen = rxRawLen - 1;
  memcpy(tail, &rxRaw[1], tailLen);
  rxRawLen = 0;
  for (uint16_t i = 0; i < tailLen; ++i) {
    feedRxByte(tail[i]);
  }
}

static void feedRxByte(uint8_t byte) {
  if (rxRawLen == 0) {
    if (byte == MUX_MAGIC_0) {
      rxRaw[0] = byte;
      rxRawLen = 1;
      rxFrameStartMs = millis();
    }
    return;
  }

  if (rxRawLen == 1) {
    if (byte == MUX_MAGIC_1) {
      rxRaw[1] = byte;
      rxRawLen = 2;
    } else if (byte == MUX_MAGIC_0) {
      rxFrameStartMs = millis();
    } else {
      rxRawLen = 0;
    }
    return;
  }

  rxRaw[rxRawLen++] = byte;

  if (rxRawLen == 6) {
    uint16_t payloadLen = static_cast<uint16_t>(rxRaw[4]) | (static_cast<uint16_t>(rxRaw[5]) << 8);
    if (!muxIsValidHostHeader(rxRaw[2], rxRaw[3], payloadLen)) {
      resyncRxBuffer();
    }
    return;
  }

  if (rxRawLen > 6) {
    uint16_t payloadLen = static_cast<uint16_t>(rxRaw[4]) | (static_cast<uint16_t>(rxRaw[5]) << 8);
    uint16_t expectedTotal = 6U + payloadLen + 2U;
    if (rxRawLen >= expectedTotal) {
      uint16_t expectedCrc = static_cast<uint16_t>(rxRaw[6U + payloadLen]) |
                             (static_cast<uint16_t>(rxRaw[7U + payloadLen]) << 8);
      uint16_t actualCrc = muxCrc16Update(0xFFFF, &rxRaw[2], 4U + payloadLen);
      if (actualCrc == expectedCrc) {
        uint8_t ch = rxRaw[2];
        uint8_t type = rxRaw[3];
        // 先复制/复位状态再分发，防止重入修改 rxRawLen
        uint8_t framePayload[MUX_MAX_PAYLOAD];
        if (payloadLen > 0) {
          memcpy(framePayload, &rxRaw[6], payloadLen);
        }
        rxRawLen = 0;
        dispatchFrame(ch, type, framePayload, payloadLen);
      } else {
        resyncRxBuffer();
      }
    }
  }
}

static void serviceUsbRx() {
  int budget = 1024;
  while (budget-- > 0 && USB_HOST_SERIAL.available() > 0) {
    int ch = USB_HOST_SERIAL.read();
    if (ch < 0) break;
    feedRxByte(static_cast<uint8_t>(ch));
  }
}

static void drainAllModemUarts() {
  for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
    slots[i].batchLen = 0;
    if (!slots[i].uartAttached || slots[i].resetActive || slots[i].uartPendingAttach || !slots[i].enLevelHigh) continue;
    HardwareSerial* uart = slots[i].uart;
    int budget = 256;
    while (budget-- > 0 && uart->available() > 0) {
      uart->read();
    }
  }
}

static bool hasImmediateFlushDelimiter(const uint8_t* data, uint16_t len) {
  for (uint16_t i = 0; i < len; ++i) {
    if (data[i] == '\n' || data[i] == '>') return true;
  }
  return false;
}

static void serviceModemUarts() {
  if (!hostActive) {
    drainAllModemUarts();
    return;
  }
  if (millis() - lastHostSeenAt > HOST_ACTIVE_TIMEOUT_MS) {
    hostActive = false;
    drainAllModemUarts();
    return;
  }

  for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
    ModemSlot& slot = slots[i];
    if (!slot.uartAttached || slot.resetActive || slot.uartPendingAttach || !slot.enLevelHigh) continue;

    HardwareSerial* uart = slot.uart;
    int avail = uart->available();
    if (avail > 0 && slot.batchLen < MUX_UART_CHUNK) {
      size_t space = static_cast<size_t>(MUX_UART_CHUNK - slot.batchLen);
      size_t toRead = static_cast<size_t>(avail) < space ? static_cast<size_t>(avail) : space;
      bool wasEmpty = (slot.batchLen == 0);
      size_t n = uart->read(&slot.batchBuf[slot.batchLen], toRead);
      if (n > 0) {
        if (wasEmpty) {
          slot.batchFirstByteUs = micros();
        }
        slot.batchLen = static_cast<uint16_t>(slot.batchLen + n);
      }
    }

    if (slot.batchLen == 0) continue;

    bool shouldFlush = (slot.batchLen >= MUX_UART_CHUNK) ||
                       hasImmediateFlushDelimiter(slot.batchBuf, slot.batchLen) ||
                       (static_cast<uint32_t>(micros() - slot.batchFirstByteUs) >= UART_COALESCE_US);
    if (!shouldFlush) continue;

    if (sendFrame(slot.channel, MUX_TYPE_UART_DATA, slot.batchBuf, slot.batchLen, false)) {
      pulseActivityLed();
      slot.batchLen = 0;
    }
  }
}

static void serviceTimers() {
  unsigned long now = millis();
  if (rxRawLen > 0 && static_cast<unsigned long>(now - rxFrameStartMs) > RX_PARTIAL_FRAME_TIMEOUT_MS) {
    resyncRxBuffer();
    rxRawLen = 0;
  }

  for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
    if (!modemRailPresent || !slots[i].desiredPowerOn) {
      slots[i].resetActive = false;
      slots[i].uartPendingAttach = false;
      continue;
    }
    if (slots[i].resetActive && static_cast<long>(now - slots[i].resetReleaseAt) >= 0) {
      slots[i].resetActive = false;
      slots[i].enLevelHigh = true;
      pinMode(slots[i].txPin, INPUT);  // 先高阻等待模组 PMIC 建立 1.8V VDD_EXT，再挂载串口 TX
      digitalWrite(slots[i].enPin, HIGH);
      slots[i].uartPendingAttach = true;
      slots[i].uartAttachAt = now + 700;
    }
    if (slots[i].uartPendingAttach && static_cast<long>(now - slots[i].uartAttachAt) >= 0) {
      slots[i].uartPendingAttach = false;
      if (slots[i].uartAttached) {
        slots[i].uart->end();
        slots[i].uartAttached = false;
      }
      slots[i].uart->setRxBufferSize(UART_RX_BUF_SIZE);
      slots[i].uart->begin(slots[i].baud, SERIAL_8N1, slots[i].rxPin, slots[i].txPin);
      slots[i].uartAttached = true;
    }
  }
  if (ledOffAt > 0 && static_cast<long>(now - ledOffAt) >= 0) {
    ledOffAt = 0;
    digitalWrite(LED_BUILTIN, HIGH);
  }
}

static uint32_t readModemRailMilliVolts() {
  uint32_t sum = 0;
  for (int i = 0; i < 4; ++i) {
    sum += analogReadMilliVolts(MODEM_PWR_SENSE_PIN);
  }
  return sum / 4U;
}

static void parkAllSlotsLow() {
  for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
    // 仅将物理引脚归零并取消定时器，不修改 slots[i].desiredPowerOn（复电后按各槽目标状态恢复）
    slots[i].resetActive = false;
    slots[i].uartPendingAttach = false;
    slots[i].enLevelHigh = false;
    detachSlotUart(&slots[i], true);
    digitalWrite(slots[i].enPin, LOW);
  }
}

static void restoreDesiredSlotsOnRailUp(unsigned long now, unsigned long attachDelayMs) {
  for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
    slots[i].resetActive = false;
    if (slots[i].desiredPowerOn && !slots[i].parkedIdle) {
      slots[i].enLevelHigh = true;
      pinMode(slots[i].txPin, INPUT);
      digitalWrite(slots[i].enPin, HIGH);
      slots[i].uartPendingAttach = true;
      slots[i].uartAttachAt = now + attachDelayMs;
    } else {
      slots[i].enLevelHigh = false;
      slots[i].uartPendingAttach = false;
      detachSlotUart(&slots[i], true);
      digitalWrite(slots[i].enPin, LOW);
    }
  }
}

// 冷启动采用与运行期复电完全一致的判据：连续 RAIL_ON_REQUIRED_STREAK (3) 次高于 RAIL_ON_MV_THRESHOLD (1650mV)
static bool probeColdStartModemRail() {
  for (uint8_t i = 0; i < RAIL_ON_REQUIRED_STREAK; ++i) {
    if (i > 0) {
      delay(RAIL_SAMPLE_INTERVAL_MS);
    }
    if (readModemRailMilliVolts() <= RAIL_ON_MV_THRESHOLD) {
      return false;
    }
  }
  return true;
}

static void serviceModemPowerSense() {
  unsigned long now = millis();
  if (static_cast<unsigned long>(now - lastRailCheckMs) < RAIL_SAMPLE_INTERVAL_MS) return;
  lastRailCheckMs = now;

  uint32_t mv = readModemRailMilliVolts();
  if (modemRailPresent) {
    if (mv < RAIL_OFF_MV_THRESHOLD) {
      if (++railOffStreak >= RAIL_OFF_REQUIRED_STREAK) {
        modemRailPresent = false;
        railOffStreak = 0;
        railOnStreak = 0;
        parkAllSlotsLow();
      }
    } else {
      railOffStreak = 0;
    }
  } else {
    if (mv > RAIL_ON_MV_THRESHOLD) {
      if (++railOnStreak >= RAIL_ON_REQUIRED_STREAK) {
        modemRailPresent = true;
        railOnStreak = 0;
        railOffStreak = 0;
        restoreDesiredSlotsOnRailUp(now, 700);
      }
    } else {
      railOnStreak = 0;
    }
  }
}

void setup() {
  // 禁止 ESP-IDF 内部日志写入 USB CDC，防止污染二进制分帧流
  esp_log_level_set("*", ESP_LOG_NONE);

  pinMode(LED_BUILTIN, OUTPUT);
  digitalWrite(LED_BUILTIN, HIGH);

  // 1) 先将所有槽位物理引脚置于安全低电平
  for (size_t i = 0; i < MUX_SLOT_COUNT; ++i) {
    pinMode(slots[i].rxPin, INPUT_PULLDOWN);
    pinMode(slots[i].enPin, OUTPUT);
    digitalWrite(slots[i].enPin, LOW);
    pinMode(slots[i].txPin, OUTPUT);
    digitalWrite(slots[i].txPin, LOW);
    slots[i].uartAttached = false;
    slots[i].enLevelHigh = false;
    slots[i].uartPendingAttach = false;
  }

  // 2) 在首次拉高 EN 前从 NVS 恢复各槽手动开关意图（跨 C3 复位/断电重启保持关机）
  initAndLoadSlotStateFromNvs();

  // 3) 先完成一次 ADC 通道初始化（Arduino-ESP32 首次 analogReadMilliVolts 会清空原 pinMode 上拉），
  //    再显式开启 ~45kΩ 硬件弱上拉：既兼容未接 R11/R12 的杜邦线环境（悬空 ~3.3V > 1650mV），
  //    也保证 v2.2 底板 J1 断电时 R12=10kΩ 将 GPIO1 拉低至 ~600mV (< 1150mV) 可靠检测掉电。
  (void)analogReadMilliVolts(MODEM_PWR_SENSE_PIN);
  gpio_pullup_en(static_cast<gpio_num_t>(MODEM_PWR_SENSE_PIN));
  gpio_pulldown_dis(static_cast<gpio_num_t>(MODEM_PWR_SENSE_PIN));
  delay(RAIL_SAMPLE_INTERVAL_MS);
  modemRailPresent = probeColdStartModemRail();
  lastRailCheckMs = millis();

  initBridgeId();

  USB_HOST_SERIAL.setRxBufferSize(UART_RX_BUF_SIZE);
  USB_HOST_SERIAL.setTxBufferSize(UART_RX_BUF_SIZE);
  USB_HOST_SERIAL.setTxTimeoutMs(5);
  USB_HOST_SERIAL.begin(115200);
  USB_HOST_SERIAL.setDebugOutput(false);

  if (modemRailPresent) {
    restoreDesiredSlotsOnRailUp(millis(), 800);
  }

  initWatchdog();
}

void loop() {
  esp_task_wdt_reset();
  serviceModemPowerSense();
  serviceUsbRx();
  serviceModemUarts();
  serviceTimers();
}
