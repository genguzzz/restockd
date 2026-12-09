import { describe, expect, it } from 'vitest'
import { renderMarkdown } from './markdown'

describe('renderMarkdown', () => {
  it('renders headings, lists with continuation lines and inline marks', () => {
    const html = renderMarkdown('### 新功能\n- **补货统计**页：`make notes`\n  续行\n- [链接](https://example.com)\n\n普通段落')
    expect(html).toBe(
      '<h5>新功能</h5><ul><li><strong>补货统计</strong>页：<code>make notes</code> 续行</li><li><a href="https://example.com" target="_blank" rel="noopener noreferrer">链接</a></li></ul><p>普通段落</p>',
    )
  })
  it('joins CJK continuation lines without a space', () => {
    expect(renderMarkdown('- 补货间隔、\n  高峰时段\n- a\n  b')).toBe('<ul><li>补货间隔、高峰时段</li><li>a b</li></ul>')
  })
  it('escapes html and refuses non-http links', () => {
    const html = renderMarkdown('- <img src=x onerror=alert(1)> [x](javascript:alert(1))')
    expect(html).not.toContain('<img')
    expect(html).not.toContain('href="javascript')
  })
})
