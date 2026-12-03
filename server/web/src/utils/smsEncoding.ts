// Exact mirror of server/api/internal/pdu/pdu.go GSM-7 / UCS-2 encoding & segmentation rules.

const GSM7_BASIC_CHARS = new Set<string>([
  '@', '£', '$', '¥', 'è', 'é', 'ù', 'ì', 'ò', 'Ç', '\n', 'Ø', 'ø', '\r', 'Å', 'å',
  'Δ', '_', 'Φ', 'Γ', 'Λ', 'Ω', 'Π', 'Ψ', 'Σ', 'Θ', 'Ξ', 'Æ', 'æ', 'ß', 'É',
  ' ', '!', '"', '#', '¤', '%', '&', '\'', '(', ')', '*', '+', ',', '-', '.', '/',
  '0', '1', '2', '3', '4', '5', '6', '7', '8', '9', ':', ';', '<', '=', '>', '?',
  '¡', 'A', 'B', 'C', 'D', 'E', 'F', 'G', 'H', 'I', 'J', 'K', 'L', 'M', 'N', 'O',
  'P', 'Q', 'R', 'S', 'T', 'U', 'V', 'W', 'X', 'Y', 'Z', 'Ä', 'Ö', 'Ñ', 'Ü', '§',
  '¿', 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l', 'm', 'n', 'o',
  'p', 'q', 'r', 's', 't', 'u', 'v', 'w', 'x', 'y', 'z', 'ä', 'ö', 'ñ', 'ü', 'à'
])

const GSM7_EXT_CHARS = new Set<string>(['\f', '^', '{', '}', '\\', '[', '~', ']', '|', '€'])

export interface SmsSegmentEstimate {
  encoding: 'GSM-7' | 'UCS-2'
  /** Number of user-visible Unicode code points */
  chars: number
  /** Number of septets (GSM-7) or UTF-16 code units (UCS-2) */
  units: number
  segments: number
  singleLimit: number
  multipartLimit: number
}

/**
 * Computes SMS encoding & segment count matching Go `pdu.EncodeSubmit` verbatim:
 * - GSM-7 basic chars = 1 septet; GSM-7 extension chars (`^ { } \ [ ~ ] | € \f`) = 2 septets (0x1B + ext).
 * - GSM-7 single limit = 160 septets; multipart = 153 septets (never splits 0x1B escape across boundary).
 * - UCS-2 uses UTF-16 code units; single limit = 70 units; multipart = 67 units (never splits surrogate pairs).
 */
export function estimateSmsSegments(text: string): SmsSegmentEstimate {
  if (!text) {
    return {
      encoding: 'GSM-7',
      chars: 0,
      units: 0,
      segments: 0,
      singleLimit: 160,
      multipartLimit: 153
    }
  }

  const codePoints = Array.from(text)
  const septets: number[] = []
  let isGsm7 = true

  for (const ch of codePoints) {
    if (GSM7_BASIC_CHARS.has(ch)) {
      septets.push(1)
    } else if (GSM7_EXT_CHARS.has(ch)) {
      septets.push(0x1b, 2)
    } else {
      isGsm7 = false
      break
    }
  }

  if (isGsm7) {
    if (septets.length <= 160) {
      return {
        encoding: 'GSM-7',
        chars: codePoints.length,
        units: septets.length,
        segments: 1,
        singleLimit: 160,
        multipartLimit: 153
      }
    }

    let segments = 0
    for (let start = 0; start < septets.length; ) {
      let limit = start + 153
      if (limit >= septets.length) {
        segments += 1
        break
      }
      if (septets[limit - 1] === 0x1b) {
        limit -= 1
      }
      segments += 1
      start = limit
    }

    return {
      encoding: 'GSM-7',
      chars: codePoints.length,
      units: septets.length,
      segments,
      singleLimit: 160,
      multipartLimit: 153
    }
  }

  // UCS-2: JavaScript strings are UTF-16 code unit sequences, matching Go `utf16.Encode([]rune(text))`.
  const unitLen = text.length
  if (unitLen <= 70) {
    return {
      encoding: 'UCS-2',
      chars: codePoints.length,
      units: unitLen,
      segments: 1,
      singleLimit: 70,
      multipartLimit: 67
    }
  }

  let segments = 0
  for (let start = 0; start < unitLen; ) {
    let limit = start + 67
    if (limit >= unitLen) {
      segments += 1
      break
    }
    const lastUnit = text.charCodeAt(limit - 1)
    if (lastUnit >= 0xd800 && lastUnit <= 0xdbff) {
      limit -= 1
    }
    segments += 1
    start = limit
  }

  return {
    encoding: 'UCS-2',
    chars: codePoints.length,
    units: unitLen,
    segments,
    singleLimit: 70,
    multipartLimit: 67
  }
}
