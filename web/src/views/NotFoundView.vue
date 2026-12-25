<script setup lang="ts">
import { NButton, NResult } from 'naive-ui'
import { RouterLink } from 'vue-router'
</script>

<template>
  <main class="not-found-page">
    <NResult status="404" title="页面不存在" description="请检查访问地址是否正确。">
      <template #footer>
        <RouterLink v-slot="{ navigate, href }" to="/" custom>
          <NButton tag="a" :href="href" type="primary" @click="navigate">返回总览</NButton>
        </RouterLink>
      </template>
    </NResult>
  </main>
</template>

<style scoped>
.not-found-page {
  min-height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px 16px;
}
</style>
