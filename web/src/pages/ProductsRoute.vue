<script setup lang="ts">
// 商品页：管理员与访客 / 普通用户共用 ProductsPage（按身份切换功能），身份变化时重新挂载
import { role } from '@/composables/useAuth'
import ProductsPage from './ProductsPage.vue'
</script>

<template>
  <products-page :key="role ?? 'unknown'" />
</template>
