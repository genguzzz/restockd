<script setup lang="ts">
// 设置 · 轮询策略：默认所有站点按自身间隔轮询；可选打开「无关注站点降频」省流量
import { computed } from 'vue'
import { NAlert, NCard, NForm, NFormItem, NSwitch } from 'naive-ui'
import type { Settings } from '@/api/types'
import MinutesInput from '@/components/MinutesInput.vue'

const model = defineModel<Settings['polling']>({ required: true })
const lazy = computed<boolean>({
  get: () => model.value.lazy ?? false,
  set: (value) => {
    model.value.lazy = value
  },
})
</script>

<template>
  <n-card title="轮询策略" size="small">
    <n-form label-placement="top" size="small">
      <n-alert type="default" :show-icon="false" class="card-note">
        默认每个站点都按自身间隔轮询（新站点通常 1 分钟一轮）。打开降频后，没有关注（管理员关注规则或普通用户关注）的站点
        才放慢：有人打开管理界面时按「有人访问时」间隔并立即刷新一次，否则按「无人访问时」间隔；降频间隔不会低于站点自身设置。
      </n-alert>
      <n-form-item label="无关注站点降频" label-placement="left">
        <n-switch v-model:value="lazy" />
      </n-form-item>
      <div v-if="lazy" class="form-row even">
        <n-form-item label="无人访问时">
          <MinutesInput v-model:value="model.idle_interval_sec" />
        </n-form-item>
        <n-form-item label="有人访问时">
          <MinutesInput v-model:value="model.viewer_interval_sec" />
        </n-form-item>
      </div>
    </n-form>
  </n-card>
</template>
