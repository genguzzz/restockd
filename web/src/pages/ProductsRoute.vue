<script setup lang="ts">
// 商品页按身份分流：管理员用完整商品页（锁单、关注规则、隐藏等），访客与普通用户用公开商品页（只读 + 关注推送）
import { defineAsyncComponent } from 'vue'
import { role } from '@/composables/useAuth'

const AdminProducts = defineAsyncComponent(() => import('./ProductsPage.vue'))
const PublicProducts = defineAsyncComponent(() => import('./PublicProductsPage.vue'))
</script>

<template>
  <admin-products v-if="role === 'admin'" />
  <public-products v-else />
</template>
