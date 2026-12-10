<script setup lang="ts">
// 设置 · 短信验证码（smshub）：站点要求短信验证手机号时，经 smshub 等待发到账号手机号的验证码
import { NAlert, NCard, NForm, NFormItem, NInput, NInputNumber } from 'naive-ui'
import type { Settings } from '@/api/types'
import SecretInput from '@/components/SecretInput.vue'
import { URL_TEXT } from '@/utils/placeholders'

const model = defineModel<Settings['sms']>({ required: true })
</script>

<template>
  <n-card title="短信验证码" size="small">
    <n-form label-placement="top" size="small">
      <n-alert type="default" :show-icon="false" class="card-note">
        站点下单前要求短信验证手机号时（如 SixtyNet），用账号里填的手机号向站点要验证码，经 smshub 等短信收码后自动提交。
        留空则不自动验证：账号会标记「需在站点处理」并通知。
      </n-alert>
      <n-form-item label="smshub 地址">
        <n-input v-model:value="model.url" :placeholder="URL_TEXT.smshub" />
      </n-form-item>
      <n-form-item label="smshub Token">
        <SecretInput v-model:value="model.token" placeholder="以 Authorization: Bearer 发送" />
      </n-form-item>
      <n-form-item label="等待短信" feedback="0 使用默认 180 秒">
        <n-input-number v-model:value="model.timeout_sec" :min="0" :max="600" :step="30" style="width: 100%">
          <template #suffix>秒</template>
        </n-input-number>
      </n-form-item>
    </n-form>
  </n-card>
</template>
