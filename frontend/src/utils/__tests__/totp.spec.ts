import { describe, expect, it } from 'vitest'

import { decodeBase32Secret, generateTotp, remainingTotpSeconds } from '../totp'

describe('totp', () => {
  it('matches the RFC 6238 SHA-1 6-digit vector at T=59', () => {
    expect(generateTotp('GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ', 59_000)).toBe('287082')
  })

  it('matches the RFC 6238 SHA-1 6-digit vector at T=1111111109', () => {
    expect(generateTotp('GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ', 1_111_111_109_000)).toBe('081804')
  })

  it('generates a 6-digit code for 31-character Microsoft secrets', () => {
    expect(generateTotp('EKB4WSD2NOLESLL77CARTEYXANDAN2Z', 1_700_000_000_000)).toMatch(/^\d{6}$/)
  })

  it('pads leftover Base32 bits so 31-character Microsoft secrets decode to 20 bytes', () => {
    expect(decodeBase32Secret('EKB4WSD2NOLESLL77CARTEYXANDAN2Z')).toHaveLength(20)
  })

  it('counts down within a 30-second window', () => {
    expect(remainingTotpSeconds(0)).toBe(30)
    expect(remainingTotpSeconds(1_000)).toBe(29)
    expect(remainingTotpSeconds(29_000)).toBe(1)
  })
})
