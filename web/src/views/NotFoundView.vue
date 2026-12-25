<script setup lang="ts">
import { NResult } from 'naive-ui'
</script>

<template>
  <NResult status="404" title="页面不存在">
    <template #footer>
      <RouterLink to="/">返回总览</RouterLink>
    </template>
  </NResult>
</template>
