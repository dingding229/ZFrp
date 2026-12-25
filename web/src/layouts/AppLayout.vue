<script setup lang="ts">
import { NAlert, NLayout, NLayoutContent, NLayoutHeader } from 'naive-ui'
import { pages } from '@/router/pages'
import { useSessionStore } from '@/stores/session'

const session = useSessionStore()
</script>

<template>
  <NLayout>
    <NLayoutHeader bordered>
      <nav aria-label="主导航">
        <RouterLink v-for="page in pages" :key="page.name" :to="{ name: page.name }">{{ page.meta.title }}</RouterLink>
      </nav>
    </NLayoutHeader>
    <NLayoutContent>
      <main>
        <NAlert v-if="session.status === 'unavailable'" type="warning">{{ session.error }}</NAlert>
        <RouterView />
      </main>
    </NLayoutContent>
  </NLayout>
</template>

<style scoped>
nav {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 16px;
  padding: 12px 16px;
}
main {
  padding: 16px;
}
</style>
