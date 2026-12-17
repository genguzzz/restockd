// 全局共享的可选出口列表（GET /api/egress）：首次使用时加载，代理订阅变化（SSE proxypool）、
// 设置保存后（refreshEgressExits）与断线重连后刷新。所有出口选择框 / 标签都从这里取
import { computed, ref, shallowRef, watch } from 'vue'
import { egressApi } from '@/api'
import type { EgressExit } from '@/api/types'
import { egressLabel, egressOptions } from '@/utils/egress'
import { liveConnected, subscribe } from './useLive'

const exits = shallowRef<EgressExit[]>([])
const loading = ref(false)
let loaded = false
let inflight: Promise<void> | null = null

function load(): Promise<void> {
  inflight ??= egressApi
    .list()
    .then((list) => {
      exits.value = list
      loaded = true
    })
    .catch(() => undefined) // 失败时标签退化为显示 ID，下次使用再试
    .finally(() => {
      loading.value = false
      inflight = null
    })
  loading.value = true
  return inflight
}

// 已加载过才刷新（未加载时等首次使用）
export function refreshEgressExits(): Promise<void> {
  return loaded ? load() : Promise.resolve()
}

subscribe('proxypool', () => void refreshEgressExits())
let everConnected = false
watch(liveConnected, (connected) => {
  if (!connected) return
  if (everConnected) void refreshEgressExits()
  everConnected = true
})

const options = computed(() => egressOptions(exits.value))
const nodeCount = computed(() => exits.value.filter((exit) => exit.kind === 'node').length)

export function useEgressExits() {
  if (!loaded && !inflight) void load()
  return {
    exits,
    loading,
    options,
    /** 订阅节点数（含手动导入） */
    nodeCount,
    label: (id: string) => egressLabel(id, exits.value),
    reload: load,
  }
}
