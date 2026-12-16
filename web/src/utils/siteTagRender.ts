// 标签下拉的渲染：选项带悬停说明，已选的小标签用站点标签的配色、不带计数
import { h } from 'vue'
import { NTag, NTooltip, type SelectOption } from 'naive-ui'
import { tagColor, tagText } from './siteTags'

export const renderTagOption = (option: SelectOption & { hint?: string }) =>
  h(NTooltip, { placement: 'right', style: { maxWidth: '280px' } }, { trigger: () => h('span', option.label as string), default: () => option.hint })

export const renderTagChip = ({ option, handleClose }: { option: SelectOption; handleClose: () => void }) =>
  h(
    NTag,
    { size: 'small', round: true, closable: true, color: tagColor(String(option.value)), onClose: (event: MouseEvent) => (event.stopPropagation(), handleClose()) },
    { default: () => tagText(String(option.value)) },
  )
