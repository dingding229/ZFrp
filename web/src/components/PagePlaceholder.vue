<script setup lang="ts">
import { NEmpty } from 'naive-ui'
import { useRoute } from 'vue-router'

const route = useRoute()
</script>

<template>
  <section>
    <h1>{{ route.meta.title }}</h1>
    <NEmpty description="当前页面暂无可展示内容" />
  </section>
</template>
