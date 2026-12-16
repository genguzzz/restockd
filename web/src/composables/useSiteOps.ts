// 站点的常用操作（启停、改间隔、立即轮询、删除），卡片与列表视图共用；忙碌状态按「站点:操作」区分
import { useMessage } from 'naive-ui'
import { sitesApi } from '@/api'
import type { Site, SiteInput } from '@/api/types'
import { useAction, useBusy } from './useAsync'
import { removeSite, toSiteInput, upsertSite } from './useSites'
import { formatInterval } from '@/utils/format'

export function useSiteOps() {
  const message = useMessage()
  const act = useAction()
  const { isBusy, track } = useBusy()
  const busy = (site: Site, op: string) => isBusy(`${site.id}:${op}`)

  const save = async (site: Site, op: string, patch: Partial<SiteInput>, success: string) => {
    const saved = await track(`${site.id}:${op}`, () => act(() => sitesApi.update(site.id, { ...toSiteInput(site), ...patch }), success))
    if (saved) upsertSite(saved)
  }
  const setEnabled = (site: Site, enabled: boolean) => save(site, 'enabled', { enabled }, enabled ? '已启用' : '已停用')
  const setIntervalSec = (site: Site, sec: number) => save(site, 'interval', { interval_sec: sec }, `已改为每 ${formatInterval(sec)}`)
  const pollNow = async (site: Site) => {
    const result = await track(`${site.id}:poll`, () => act(() => sitesApi.poll(site.id)))
    if (result) message.success(`${site.name} 轮询完成，共 ${result.products} 个商品`)
  }
  const remove = async (site: Site) => {
    if (await act(() => sitesApi.remove(site.id), '已删除')) removeSite(site.id)
  }
  return { busy, setEnabled, setIntervalSec, pollNow, remove }
}
