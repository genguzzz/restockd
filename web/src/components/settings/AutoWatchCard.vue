<script setup lang="ts">
// 设置 · 自动关注：秒没的商品自动加关注（有号池就自动锁单），关注的商品长时间卖不完就自动停用
import { NAlert, NCard, NForm, NFormItem, NInputNumber, NSwitch } from 'naive-ui'
import type { Settings } from '@/api/types'

const model = defineModel<Settings['auto_watch']>({ required: true })
</script>

<template>
  <n-card title="自动关注" size="small">
    <n-form label-placement="top" size="small">
      <n-alert type="default" :show-icon="false" class="card-note">
        热门：商品 30 天内多次补货后几分钟就售罄，自动加关注（站点号池有可用账号时同时开号池自动锁单）。
        冷门：关注的商品补货后在售超过时限仍没卖完，自动停用关注；之后再秒没会自动恢复，手动停用的不会。
        只对按关注间隔轮询的站点有效（无关注的站点一小时才轮询一次，看不出几分钟内售罄）。
      </n-alert>
      <n-form-item label="启用">
        <n-switch :value="!model.disabled" @update:value="(on: boolean) => (model.disabled = !on)" />
      </n-form-item>
      <n-form-item label="补货后几分钟内售罄算「秒没」">
        <n-input-number v-model:value="model.hot_sold_out_min" :min="1" :max="120" style="width: 100%">
          <template #suffix>分钟</template>
        </n-input-number>
      </n-form-item>
      <n-form-item label="30 天内秒没几次自动关注">
        <n-input-number v-model:value="model.hot_count" :min="1" :max="20" style="width: 100%">
          <template #suffix>次</template>
        </n-input-number>
      </n-form-item>
      <n-form-item label="在售多久没卖完自动停用关注">
        <n-input-number v-model:value="model.cold_unsold_min" :min="5" :max="1440" style="width: 100%">
          <template #suffix>分钟</template>
        </n-input-number>
      </n-form-item>
    </n-form>
  </n-card>
</template>
