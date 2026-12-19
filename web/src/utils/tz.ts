// 全站时间统一按 UTC+8（北京时间）显示与统计，与浏览器所在时区无关。
// 中国不实行夏令时，固定偏移即准确：wall() 返回一个 Date，它的 getUTC* 字段就是北京时间的年月日时分秒。
export const TZ_OFFSET_MS = 8 * 3600_000
export const TZ_LABEL = 'UTC+8'

type TimeInput = Date | number | string

/** 北京时间「钟面」：用 getUTCFullYear / getUTCHours / getUTCDay… 读取 */
export function wall(input: TimeInput): Date {
  return new Date(new Date(input).getTime() + TZ_OFFSET_MS)
}

/** 钟面 Date（用 setUTC* 改过）转回真实时间戳 */
export function fromWall(date: Date): number {
  return date.getTime() - TZ_OFFSET_MS
}

const pad = (n: number) => String(n).padStart(2, '0')

/** 北京时间的各字段 */
export function parts(input: TimeInput) {
  const d = wall(input)
  return {
    year: d.getUTCFullYear(),
    month: d.getUTCMonth() + 1,
    day: d.getUTCDate(),
    hour: d.getUTCHours(),
    minute: d.getUTCMinutes(),
    second: d.getUTCSeconds(),
    /** 0 = 周日 … 6 = 周六 */
    weekday: d.getUTCDay(),
  }
}

export function hourOf(input: TimeInput): number {
  return wall(input).getUTCHours()
}

/** 周一 0 … 周日 6 */
export function weekdayOf(input: TimeInput): number {
  return (wall(input).getUTCDay() + 6) % 7
}

/** YYYY-MM-DD */
export function ymd(input: TimeInput): string {
  const p = parts(input)
  return `${p.year}-${pad(p.month)}-${pad(p.day)}`
}

/** MM-DD */
export function md(input: TimeInput): string {
  const p = parts(input)
  return `${pad(p.month)}-${pad(p.day)}`
}

/** HH:mm */
export function hm(input: TimeInput): string {
  const p = parts(input)
  return `${pad(p.hour)}:${pad(p.minute)}`
}

/** YYYY-MM-DD HH:mm:ss */
export function ymdhms(input: TimeInput): string {
  const p = parts(input)
  return `${ymd(input)} ${pad(p.hour)}:${pad(p.minute)}:${pad(p.second)}`
}
