<script setup lang="ts">
import { NEmpty } from 'naive-ui'
import { useRoute } from 'vue-router'

const route = useRoute()
</script>

<template>
  <section>
    <h1>{{ route.meta.title }}</h1>
    <NEmpty description="此页面尚未实现" />
  </section>
</template>
