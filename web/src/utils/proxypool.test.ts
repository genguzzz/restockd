// 代理订阅工具单元测试
import { describe, expect, it } from 'vitest'
import type { ProxyNode } from '@/api/types'
import { expiryText, filterNodes, formatBytes, nodeSources, nodeTestText, nodeTestType, trafficPercent, trafficText } from './proxypool'

const node = (id: string, fields: Partial<ProxyNode> = {}): ProxyNode => ({
  id,
  name: id,
  type: 'vless',
  server: `${id}.example.com`,
  port: 443,
  source: 'ab12',
  source_name: '机场A',
  enabled: true,
  local_port: 20000,
  ...fields,
})

describe('proxypool', () => {
  it('formats bytes', () => {
    expect(formatBytes(0)).toBe('0 B')
    expect(formatBytes(512)).toBe('512 B')
    expect(formatBytes(1536)).toBe('1.5 KB')
    expect(formatBytes(200 * 1024 ** 3)).toBe('200 GB')
    expect(formatBytes(1024 ** 4)).toBe('1 TB')
  })
  it('describes traffic', () => {
    const gb = 1024 ** 3
    expect(trafficText({ upload: gb, download: 9 * gb, total: 100 * gb, expire: 0 })).toBe('已用 10 GB / 100 GB（10%）')
    expect(trafficText({ upload: 0, download: gb, total: 0, expire: 0 })).toBe('已用 1 GB')
    expect(trafficPercent({ upload: 0, download: 200 * gb, total: 100 * gb, expire: 0 })).toBe(100)
    expect(trafficPercent({ upload: 0, download: gb, total: 0, expire: 0 })).toBeNull()
  })
  it('describes expiry', () => {
    const now = Date.UTC(2026, 11, 17, 0, 0, 0)
    expect(expiryText(0, now)).toBeNull()
    expect(expiryText(now / 1000 - 10, now)?.type).toBe('error')
    expect(expiryText(now / 1000 + 3 * 86400, now)).toMatchObject({ type: 'warning' })
    expect(expiryText(now / 1000 + 30 * 86400, now)?.text).toContain('30 天后')
  })
  it('describes node tests', () => {
    expect(nodeTestText({ ok: true, ms: 120, ip: '1.2.3.4', loc: 'HK', tested_at: '' })).toBe('120ms · 1.2.3.4 · HK')
    expect(nodeTestText({ ok: false, error: 'timeout', tested_at: '' })).toBe('timeout')
    expect(nodeTestType({ ok: true, ms: 900, tested_at: '' })).toBe('warning')
    expect(nodeTestType({ ok: false, tested_at: '' })).toBe('error')
  })
  it('filters, searches and sorts nodes', () => {
    const nodes = [
      node('a', { test: { ok: true, ms: 300, tested_at: '' } }),
      node('b', { source: 'manual', source_name: '', type: 'trojan' }),
      node('c', { test: { ok: false, tested_at: '' } }),
      node('d', { test: { ok: true, ms: 80, tested_at: '' } }),
    ]
    expect(filterNodes(nodes, { source: 'manual', keyword: '', byLatency: false }).map((x) => x.id)).toEqual(['b'])
    expect(filterNodes(nodes, { source: '', keyword: 'TROJAN', byLatency: false }).map((x) => x.id)).toEqual(['b'])
    expect(filterNodes(nodes, { source: '', keyword: '', byLatency: true }).map((x) => x.id)).toEqual(['d', 'a', 'c', 'b'])
    expect(nodeSources(nodes)).toEqual([
      { label: '机场A（3）', value: 'ab12' },
      { label: '手动导入（1）', value: 'manual' },
    ])
  })
})
