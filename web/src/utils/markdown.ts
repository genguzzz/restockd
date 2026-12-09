// 极简 Markdown → HTML（更新日志用）：标题、无序列表（含续行）、段落、**粗体**、`代码`、[链接](https://…)。
// 先整体转义再加标签，链接只接受 http(s)，输出可以安全地 v-html。
// 续行拼接：两侧都是中日韩文字或全角标点时不加空格
const CJK = /[\u2e80-\u9fff\uff00-\uffef\u3000-\u303f]/
const join = (a: string, b: string) => a + (CJK.test(a.slice(-1)) && CJK.test(b.charAt(0)) ? '' : ' ') + b

const escape = (text: string) => text.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;')

function inline(text: string): string {
  return escape(text)
    .replace(/`([^`]+)`/g, '<code>$1</code>')
    .replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')
    .replace(/\[([^\]]+)\]\((https?:\/\/[^)\s]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>')
}

export function renderMarkdown(source: string): string {
  const out: string[] = []
  let list: string[] | null = null
  let paragraph: string[] | null = null
  const flush = () => {
    if (list) out.push(`<ul>${list.map((item) => `<li>${inline(item)}</li>`).join('')}</ul>`)
    if (paragraph) out.push(`<p>${inline(paragraph.reduce(join))}</p>`)
    list = null
    paragraph = null
  }
  for (const raw of source.replace(/\r\n/g, '\n').split('\n')) {
    const line = raw.trimEnd()
    const heading = /^(#{1,6})\s+(.*)$/.exec(line)
    const bullet = /^\s*[-*]\s+(.*)$/.exec(line)
    if (!line.trim()) {
      flush()
    } else if (heading) {
      flush()
      const level = Math.min(6, heading[1].length + 2) // 日志里的 ## / ### 降两级显示
      out.push(`<h${level}>${inline(heading[2])}</h${level}>`)
    } else if (bullet) {
      if (paragraph) flush()
      list ??= []
      list.push(bullet[1])
    } else if (list && /^\s+/.test(raw)) {
      list[list.length - 1] = join(list[list.length - 1], line.trim()) // 列表项续行
    } else {
      if (list) flush()
      paragraph ??= []
      paragraph.push(line.trim())
    }
  }
  flush()
  return out.join('')
}
