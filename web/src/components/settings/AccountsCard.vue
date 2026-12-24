<script setup lang="ts">
// 设置 · 账号巡检：定期校验登录状态，会话失效自动登录；密码被拒的账号移出号池并告警
import { NAlert, NCard, NForm, NFormItem, NInput, NInputNumber } from 'naive-ui'
import type { Settings } from '@/api/types'

const model = defineModel<Settings['accounts']>({ required: true })
</script>

<template>
  <n-card title="账号巡检" size="small">
    <n-form label-placement="top" size="small">
      <n-alert type="default" :show-icon="false" class="card-note">
        按间隔校验每个账号的登录状态（同一站点每分钟最多校验一个）；会话失效时用托管密码自动登录。
        密码被拒的账号移出号池，号池改用下一个账号并发出「账号」事件通知。0 为关闭。
      </n-alert>
      <n-form-item label="巡检间隔">
        <n-input-number v-model:value="model.check_interval_min" :min="0" :max="1440" style="width: 100%">
          <template #suffix>分钟</template>
        </n-input-number>
      </n-form-item>
      <n-form-item label="账号页链接（附在锁单通知里，{username} 换成账号用户名）">
        <n-input v-model:value="model.link_template" placeholder="https://desk.example.com/admin/m/{username}" clearable @clear="model.link_template = ''" />
      </n-form-item>
    </n-form>
  </n-card>
</template>
