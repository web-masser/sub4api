/** RFC 6238 TOTP helpers for admin mailbox 2FA display. */

const BASE32_ALPHABET = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'

export function remainingTotpSeconds(nowMs = Date.now(), period = 30): number {
  const elapsed = Math.floor(nowMs / 1000) % period
  return period - elapsed
}

export function decodeBase32Secret(secret: string): Uint8Array {
  const cleaned = String(secret || '').toUpperCase().replace(/[\s=]/g, '')
  if (!cleaned) {
    throw new Error('2FA secret is empty')
  }
  let bits = ''
  for (const char of cleaned) {
    const value = BASE32_ALPHABET.indexOf(char)
    if (value < 0) {
      throw new Error('2FA secret is not valid Base32')
    }
    bits += value.toString(2).padStart(5, '0')
  }
  const bytes = new Uint8Array(Math.ceil(bits.length / 8))
  const paddedBits = bits.padEnd(bytes.length * 8, '0')
  for (let i = 0; i < bytes.length; i += 1) {
    bytes[i] = Number.parseInt(paddedBits.slice(i * 8, i * 8 + 8), 2)
  }
  return bytes
}

function rotl(value: number, bits: number): number {
  return ((value << bits) | (value >>> (32 - bits))) >>> 0
}

function sha1(message: Uint8Array): Uint8Array {
  const bitLen = message.length * 8
  const pad = (64 - ((message.length + 9) % 64)) % 64
  const total = message.length + 1 + pad + 8
  const bytes = new Uint8Array(total)
  bytes.set(message)
  bytes[message.length] = 0x80
  const view = new DataView(bytes.buffer)
  view.setUint32(total - 8, Math.floor(bitLen / 0x100000000))
  view.setUint32(total - 4, bitLen >>> 0)

  let h0 = 0x67452301
  let h1 = 0xefcdab89
  let h2 = 0x98badcfe
  let h3 = 0x10325476
  let h4 = 0xc3d2e1f0
  const w = new Uint32Array(80)

  for (let offset = 0; offset < total; offset += 64) {
    for (let i = 0; i < 16; i += 1) {
      w[i] = view.getUint32(offset + i * 4)
    }
    for (let i = 16; i < 80; i += 1) {
      w[i] = rotl(w[i - 3] ^ w[i - 8] ^ w[i - 14] ^ w[i - 16], 1)
    }

    let a = h0
    let b = h1
    let c = h2
    let d = h3
    let e = h4
    for (let i = 0; i < 80; i += 1) {
      let f: number
      let k: number
      if (i < 20) {
        f = (b & c) | (~b & d)
        k = 0x5a827999
      } else if (i < 40) {
        f = b ^ c ^ d
        k = 0x6ed9eba1
      } else if (i < 60) {
        f = (b & c) | (b & d) | (c & d)
        k = 0x8f1bbcdc
      } else {
        f = b ^ c ^ d
        k = 0xca62c1d6
      }
      const temp = (rotl(a, 5) + f + e + k + w[i]) >>> 0
      e = d
      d = c
      c = rotl(b, 30)
      b = a
      a = temp
    }
    h0 = (h0 + a) >>> 0
    h1 = (h1 + b) >>> 0
    h2 = (h2 + c) >>> 0
    h3 = (h3 + d) >>> 0
    h4 = (h4 + e) >>> 0
  }

  const digest = new Uint8Array(20)
  const digestView = new DataView(digest.buffer)
  digestView.setUint32(0, h0)
  digestView.setUint32(4, h1)
  digestView.setUint32(8, h2)
  digestView.setUint32(12, h3)
  digestView.setUint32(16, h4)
  return digest
}

function concatBytes(left: Uint8Array, right: Uint8Array): Uint8Array {
  const out = new Uint8Array(left.length + right.length)
  out.set(left)
  out.set(right, left.length)
  return out
}

function hmacSha1(key: Uint8Array, message: Uint8Array): Uint8Array {
  const blockSize = 64
  let actualKey = key
  if (actualKey.length > blockSize) {
    actualKey = sha1(actualKey)
  }
  const inner = new Uint8Array(blockSize)
  const outer = new Uint8Array(blockSize)
  inner.set(actualKey)
  outer.set(actualKey)
  for (let i = 0; i < blockSize; i += 1) {
    inner[i] ^= 0x36
    outer[i] ^= 0x5c
  }
  return sha1(concatBytes(outer, sha1(concatBytes(inner, message))))
}

export function generateTotp(
  secret: string,
  nowMs = Date.now(),
  period = 30,
  digits = 6
): string {
  const keyBytes = decodeBase32Secret(secret)
  const counter = Math.floor(Math.floor(nowMs / 1000) / period)
  const buffer = new Uint8Array(8)
  const view = new DataView(buffer.buffer)
  view.setUint32(0, Math.floor(counter / 0x100000000))
  view.setUint32(4, counter >>> 0)
  const hmac = hmacSha1(keyBytes, buffer)
  const offset = hmac[hmac.length - 1] & 0x0f
  const binary =
    ((hmac[offset] & 0x7f) << 24) |
    ((hmac[offset + 1] & 0xff) << 16) |
    ((hmac[offset + 2] & 0xff) << 8) |
    (hmac[offset + 3] & 0xff)
  const otp = binary % (10 ** digits)
  return String(otp).padStart(digits, '0')
}
