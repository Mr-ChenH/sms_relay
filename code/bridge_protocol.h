#pragma once

#include <Arduino.h>
#include <stdint.h>
#include <stddef.h>

// ---- 硬件引脚映射（ESP32-C3 SuperMini） ----
// Slot 0: 保持与初代接线 100% 兼容（UART1）
#define SLOT0_TX_PIN 3
#define SLOT0_RX_PIN 4
#define SLOT0_EN_PIN 5

// Slot 1: 第二路独立硬件串口（UART0 重映射，避开 Strapping 引脚 GPIO2/8/9 与 GPIO21）
#define SLOT1_TX_PIN 6
#define SLOT1_RX_PIN 7
#define SLOT1_EN_PIN 10

// 底板 MODEM_5V 掉电检测引脚（R11=10k 接 MODEM_5V，R12=10k 接 GND；裸线未接时内部上拉保持高电平自动兼容）
#define MODEM_PWR_SENSE_PIN 1

#ifndef LED_BUILTIN
#define LED_BUILTIN 8
#endif

#define DEFAULT_MODEM_BAUD 115200UL
#define UART_RX_BUF_SIZE   4096

// ---- Mux Protocol v1 常量 ----
static const uint8_t  MUX_MAGIC_0      = 0xA5;
static const uint8_t  MUX_MAGIC_1      = 0x5A;
static const uint8_t  MUX_PROTO_VER    = 1;
static const uint16_t MUX_MAX_PAYLOAD  = 1024;
static const uint16_t MUX_UART_CHUNK   = 256;
static const uint16_t MUX_MAX_FRAME    = 6 + MUX_MAX_PAYLOAD + 2;

// 通道定义
static const uint8_t MUX_CH_CONTROL = 0x00;
static const uint8_t MUX_CH_SLOT0   = 0x01;
static const uint8_t MUX_CH_SLOT1   = 0x02;
static const uint8_t MUX_SLOT_COUNT = 2;

// 帧类型定义
static const uint8_t MUX_TYPE_HELLO           = 0x01;
static const uint8_t MUX_TYPE_HELLO_ACK       = 0x81;
static const uint8_t MUX_TYPE_PING            = 0x02;
static const uint8_t MUX_TYPE_PONG            = 0x82;
static const uint8_t MUX_TYPE_SLOT_POWER      = 0x03;
static const uint8_t MUX_TYPE_SLOT_POWER_ACK  = 0x83;
static const uint8_t MUX_TYPE_UART_CONFIG     = 0x04;
static const uint8_t MUX_TYPE_UART_CONFIG_ACK = 0x84;
static const uint8_t MUX_TYPE_UART_DATA       = 0x10;
static const uint8_t MUX_TYPE_ERROR           = 0xFF;

// 电源控制动作
static const uint8_t POWER_ACTION_OFF   = 0;
static const uint8_t POWER_ACTION_ON    = 1;
static const uint8_t POWER_ACTION_RESET = 2;
static const uint8_t POWER_ACTION_PARK  = 3;  // 空槽/无响应槽物理归零，不标记为手动关机

// 电源控制回执状态码（MUX_TYPE_SLOT_POWER_ACK payload[2]）
static const uint8_t POWER_STATUS_OK       = 0;
static const uint8_t POWER_STATUS_INVALID  = 1;
static const uint8_t POWER_STATUS_NO_RAIL  = 2;
static const uint8_t POWER_STATUS_SLOT_OFF = 3;  // 槽位处于手动关机态，拒绝自动复位拉起
static const uint8_t POWER_STATUS_NVS_FAIL = 4;  // 当前动作已执行，但 NVS 跨重启持久化失败

// 校验宿主机发往桥接器的帧头合法性，防止噪声伪造超大长度吞噬后续真实帧
static inline bool muxIsValidHostHeader(uint8_t channel, uint8_t type, uint16_t length) {
  if (length > MUX_MAX_PAYLOAD) return false;
  if (channel == MUX_CH_CONTROL) {
    return type == MUX_TYPE_HELLO ||
           type == MUX_TYPE_PING ||
           type == MUX_TYPE_SLOT_POWER ||
           type == MUX_TYPE_UART_CONFIG;
  }
  if (channel == MUX_CH_SLOT0 || channel == MUX_CH_SLOT1) {
    return type == MUX_TYPE_UART_DATA && length > 0;
  }
  return false;
}

// CRC-16/CCITT-FALSE (poly=0x1021, init=0xFFFF)
static inline uint16_t muxCrc16Update(uint16_t crc, const uint8_t* data, size_t len) {
  for (size_t i = 0; i < len; ++i) {
    crc ^= static_cast<uint16_t>(data[i]) << 8;
    for (uint8_t bit = 0; bit < 8; ++bit) {
      if (crc & 0x8000) {
        crc = static_cast<uint16_t>((crc << 1) ^ 0x1021);
      } else {
        crc = static_cast<uint16_t>(crc << 1);
      }
    }
  }
  return crc;
}
