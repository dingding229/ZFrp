<script setup lang="ts">
import { Edit3, Plus, RotateCcw, Trash2 } from 'lucide-vue-next'
import { NButton, NFormItem, NIcon, NInput, NTag } from 'naive-ui'
import { reactive, ref, watch } from 'vue'
import type { Schemas } from '@/api/client'

type HeaderValues = Schemas['HeaderValues']
type ExistingAction = 'keep' | 'override' | 'delete'

interface ExistingEntry {
  action: ExistingAction
  value: string
}

interface NewPair {
  key: string
  value: string
}

const props = defineProps<{
  label: string
  hint?: string
  existingNames: string[]
  resetKey: number
}>()

const emit = defineEmits<{
  'update:value': [value: HeaderValues | undefined]
}>()

const existingMap = reactive<Record<string, ExistingEntry>>({})
const newPairs = ref<NewPair[]>([])

function initFromProps() {
  for (const key of Object.keys(existingMap)) {
    delete existingMap[key]
  }
  for (const name of props.existingNames) {
    existingMap[name] = { action: 'keep', value: '' }
  }
  newPairs.value = []
  emitValue()
}

function buildValue(): HeaderValues | undefined {
  const out: HeaderValues = {}
  const lowerToKey = new Map<string, string>()

  for (const [name, entry] of Object.entries(existingMap)) {
    if (entry.action === 'delete') {
      out[name] = null
      lowerToKey.set(name.toLowerCase(), name)
    } else if (entry.action === 'override') {
      out[name] = entry.value
      lowerToKey.set(name.toLowerCase(), name)
    }
  }

  for (const pair of newPairs.value) {
    const k = pair.key.trim()
    if (!k) continue
    const prevKey = lowerToKey.get(k.toLowerCase())
    if (prevKey && prevKey !== k) {
      delete out[prevKey]
    }
    out[k] = pair.value
    lowerToKey.set(k.toLowerCase(), k)
  }

  return Object.keys(out).length > 0 ? out : undefined
}

function emitValue() {
  emit('update:value', buildValue())
}

watch(
  () => [props.resetKey, props.existingNames.join('\0')] as const,
  () => {
    initFromProps()
  },
  { immediate: true },
)

watch(
  [existingMap, newPairs],
  () => {
    emitValue()
  },
  { deep: true },
)

function setAction(name: string, action: ExistingAction) {
  const entry = existingMap[name]
  if (!entry) return
  entry.action = action
  if (action !== 'override') entry.value = ''
}

function addPair() {
  newPairs.value.push({ key: '', value: '' })
}

function removePair(idx: number) {
  newPairs.value.splice(idx, 1)
}
</script>

<template>
  <NFormItem :label="label" :feedback="hint">
    <div class="headers-editor">
      <div v-if="existingNames.length > 0" class="existing-list">
        <div v-for="name in existingNames" :key="name" class="existing-row">
          <div class="existing-head">
            <div class="existing-name-wrap">
              <span class="mono existing-name">{{ name }}</span>
              <NTag
                v-if="existingMap[name]?.action === 'keep'"
                size="small"
                :bordered="false"
              >
                已设置（值已隐藏）
              </NTag>
              <NTag
                v-else-if="existingMap[name]?.action === 'override'"
                size="small"
                type="info"
                :bordered="false"
              >
                将覆盖为新值
              </NTag>
              <NTag
                v-else-if="existingMap[name]?.action === 'delete'"
                size="small"
                type="error"
                :bordered="false"
              >
                保存时删除
              </NTag>
            </div>

            <div class="existing-actions">
              <NButton
                v-if="existingMap[name]?.action !== 'override'"
                size="tiny"
                secondary
                @click="setAction(name, 'override')"
              >
                <template #icon><NIcon :component="Edit3" /></template>
                覆盖
              </NButton>
              <NButton
                v-if="existingMap[name]?.action !== 'delete'"
                size="tiny"
                type="error"
                quaternary
                @click="setAction(name, 'delete')"
              >
                <template #icon><NIcon :component="Trash2" /></template>
                删除
              </NButton>
              <NButton
                v-if="existingMap[name]?.action !== 'keep'"
                size="tiny"
                quaternary
                @click="setAction(name, 'keep')"
              >
                <template #icon><NIcon :component="RotateCcw" /></template>
                保留原值
              </NButton>
            </div>
          </div>

          <NInput
            v-if="existingMap[name]?.action === 'override'"
            v-model:value="existingMap[name]!.value"
            type="password"
            show-password-on="click"
            :placeholder="`输入 ${name} 的新值`"
          />
        </div>
      </div>

      <div v-for="(pair, idx) in newPairs" :key="idx" class="kv-row">
        <NInput v-model:value="pair.key" placeholder="Header 名称（不区分大小写）" />
        <NInput
          v-model:value="pair.value"
          type="password"
          show-password-on="click"
          placeholder="Header 值（只写不读）"
        />
        <NButton quaternary type="error" aria-label="移除新增行" @click="removePair(idx)">
          <template #icon><NIcon :component="Trash2" /></template>
        </NButton>
      </div>

      <div>
        <NButton size="small" secondary @click="addPair">
          <template #icon><NIcon :component="Plus" /></template>
          添加头字段
        </NButton>
      </div>
    </div>
  </NFormItem>
</template>

<style scoped>
.headers-editor {
  display: flex;
  flex-direction: column;
  gap: 8px;
  width: 100%;
}

.existing-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.existing-row {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 8px 10px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
}

.existing-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px 10px;
}

.existing-name-wrap {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  min-width: 0;
}

.existing-name {
  font-weight: 600;
  font-size: 13px;
  overflow-wrap: anywhere;
}

.existing-actions {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px;
}

.kv-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) auto;
  gap: 8px;
  align-items: center;
}

@media (max-width: 540px) {
  .kv-row {
    grid-template-columns: 1fr;
  }
}
</style>
