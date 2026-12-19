import { describe, expect, it } from 'vitest'
import { fromWall, hm, hourOf, wall, weekdayOf, ymd, ymdhms } from './tz'

describe('UTC+8 helpers', () => {
  it('formats in Beijing time regardless of the browser zone', () => {
    // 2026-12-18T20:30:05Z = 2026-12-19 04:30:05 UTC+8 (a Saturday)
    const t = '2026-12-18T20:30:05Z'
    expect(ymdhms(t)).toBe('2026-12-19 04:30:05')
    expect(ymd(t)).toBe('2026-12-19')
    expect(hm(t)).toBe('04:30')
    expect(hourOf(t)).toBe(4)
    expect(weekdayOf(t)).toBe(5) // Monday = 0 … Saturday = 5
  })
  it('round-trips wall clock edits', () => {
    const d = wall('2026-12-18T20:30:05Z')
    d.setUTCHours(0, 0, 0, 0) // Beijing midnight of 12-19
    expect(new Date(fromWall(d)).toISOString()).toBe('2026-12-18T16:00:00.000Z')
  })
})
