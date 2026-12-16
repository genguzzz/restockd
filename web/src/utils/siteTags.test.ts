import { describe, expect, it } from 'vitest'
import type { Site } from '@/api/types'
import { matchTags, siteTagDef, sortTags, tagCounts, tagSelectOptions, tagText, SITE_TAGS, SITE_TAG_GROUPS } from './siteTags'

const site = (tags?: string[]) => ({ id: 'x', tags }) as Site

describe('site tags', () => {
  it('has unique keys in known groups', () => {
    const keys = SITE_TAGS.map((tag) => tag.key)
    expect(new Set(keys).size).toBe(keys.length)
    const groups = new Set(SITE_TAG_GROUPS.map((group) => group.key))
    expect(SITE_TAGS.every((tag) => groups.has(tag.group))).toBe(true)
  })

  it('describes builtin and custom tags', () => {
    expect(tagText('lingche')).toBe('🚐 灵车')
    expect(siteTagDef('lingche').hint).toContain('漂移')
    expect(siteTagDef('我的标签')).toMatchObject({ label: '我的标签', group: 'custom' })
  })

  it('sorts builtin first in catalog order', () => {
    expect(sortTags(['自定义', 'lingche', 'giant'])).toEqual(['giant', 'lingche', '自定义'])
  })

  it('matches any / all', () => {
    expect(matchTags(site(['lingche', 'new']), ['lingche', 'sellout'], false)).toBe(true)
    expect(matchTags(site(['lingche', 'new']), ['lingche', 'sellout'], true)).toBe(false)
    expect(matchTags(site(undefined), [], true)).toBe(true)
  })

  it('builds grouped options with counts and custom group', () => {
    const counts = tagCounts([site(['lingche', 'x1']), site(['lingche'])])
    expect(counts.get('lingche')).toBe(2)
    const groups = tagSelectOptions(counts.keys(), counts)
    expect(groups.at(-1)?.key).toBe('custom')
    const tier = groups.find((group) => group.key === 'tier')!
    expect(tier.children.find((child) => child.value === 'lingche')?.label).toBe('🚐 灵车（2）')
  })
})
