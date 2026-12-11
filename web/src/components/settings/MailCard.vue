<script setup lang="ts">
// 设置 · 邮件验证码（mailhub）：站点登录要邮件验证码时，经 mailhub 等待发到账号登录邮箱的验证码
import { NAlert, NCard, NForm, NFormItem, NInput, NInputNumber } from 'naive-ui'
import type { Settings } from '@/api/types'
import SecretInput from '@/components/SecretInput.vue'
import { URL_TEXT } from '@/utils/placeholders'

const model = defineModel<Settings['mail']>({ required: true })
</script>

<template>
  <n-card title="邮件验证码" size="small">
    <n-form label-placement="top" size="small">
      <n-alert type="default" :show-icon="false" class="card-note">
        站点登录时要求邮件验证码（如搬瓦工的新设备验证）时，经 mailhub 等发到账号登录邮箱的验证码后自动提交。
        留空则这类站点不能自动登录，只能粘贴浏览器 Cookie。
      </n-alert>
      <n-form-item label="mailhub 地址">
        <n-input v-model:value="model.url" :placeholder="URL_TEXT.mailhub" />
      </n-form-item>
      <n-form-item label="mailhub Token">
        <SecretInput v-model:value="model.token" placeholder="以 Authorization: Bearer 发送" />
      </n-form-item>
      <n-form-item label="等待邮件" feedback="0 使用默认 180 秒">
        <n-input-number v-model:value="model.timeout_sec" :min="0" :max="600" :step="30" style="width: 100%">
          <template #suffix>秒</template>
        </n-input-number>
      </n-form-item>
    </n-form>
  </n-card>
</template>
