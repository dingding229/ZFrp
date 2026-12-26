<script setup lang="ts">
import { Edit3, Plus, RotateCcw, Trash2 } from 'lucide-vue-next'
import { NButton, NCheckbox, NFormItem, NIcon, NInput, NTag } from 'naive-ui'
import type { HeaderEditorState, HeaderExistingEntry } from './tunnelMeta'

const props = withDefaults(
  defineProps<{
    label: string
    hint?: string
    state: HeaderEditorState
    disabled?: boolean
    existingCleared?: boolean
  }>(),
  {
    existingCleared: false,
  },
)

function setAction(name: string, action: HeaderExistingEntry['action']) {
  const entry = props.state.existing[name]
  if (!entry) return
  entry.action = action
  if (action !== 'override') {
    entry.value = ''
    entry.allowEmpty = false
  }
}

function addPair() {
  props.state.added.push({ key: '', value: '', allowEmpty: false })
}

function removePair(idx: number) {
  props.state.added.splice(idx, 1)
}
</script>

<template>
  <NFormItem :label="label" :feedback="hint">
    <div class="headers-editor">
      <div v-if="Object.keys(state.existing).length > 0" class="existing-list">
        <div
          v-for="(entry, name) in state.existing"
          :key="name"
          class="existing-row"
        >
          <div class="existing-head">
            <div class="existing-name-wrap">
              <span class="mono existing-name">{{ name }}</span>
              <NTag
                v-if="entry.action === 'keep' && existingCleared"
                size="small"
                type="warning"
                :bordered="false"
              >
                更换插件后原值将清除
              </NTag>
              <NTag v-else-if="entry.action === 'keep'" size="small" :bordered="false">
                已设置（值已隐藏）
              </NTag>
              <NTag
                v-else-if="entry.action === 'override'"
                size="small"
                type="info"
                :bordered="false"
              >
                {{ existingCleared ? '重设为新值' : '将覆盖为新值' }}
              </NTag>
              <NTag
                v-else-if="entry.action === 'delete'"
                size="small"
                type="error"
                :bordered="false"
              >
                保存时删除
              </NTag>
            </div>

            <div class="existing-actions">
              <NButton
                v-if="entry.action !== 'override'"
                size="small"
                secondary
                :disabled="disabled"
                @click="setAction(String(name), 'override')"
              >
                <template #icon><NIcon :component="Edit3" aria-hidden="true" /></template>
                {{ existingCleared ? '重设新值' : '覆盖' }}
              </NButton>
              <NButton
                v-if="!existingCleared && entry.action !== 'delete'"
                size="small"
                type="error"
                quaternary
                :disabled="disabled"
                @click="setAction(String(name), 'delete')"
              >
                <template #icon><NIcon :component="Trash2" aria-hidden="true" /></template>
                删除
              </NButton>
              <NButton
                v-if="entry.action !== 'keep'"
                size="small"
                quaternary
                :disabled="disabled"
                @click="setAction(String(name), 'keep')"
              >
                <template #icon><NIcon :component="RotateCcw" aria-hidden="true" /></template>
                {{ existingCleared ? '取消重设' : '保留原值' }}
              </NButton>
            </div>
          </div>

          <template v-if="entry.action === 'override'">
            <NInput
              v-model:value="entry.value"
              type="password"
              show-password-on="click"
              :disabled="disabled"
              :status="entry.value === '' && !entry.allowEmpty ? 'error' : undefined"
              :placeholder="`输入 ${name} 的新值`"
            />
            <div class="empty-opt-row">
              <NCheckbox v-model:checked="entry.allowEmpty" :disabled="disabled">
                允许覆盖为空字符串
              </NCheckbox>
              <span v-if="entry.value === '' && !entry.allowEmpty" class="row-err">
                请输入新值，或勾选“允许覆盖为空字符串”
              </span>
            </div>
          </template>
        </div>
      </div>

      <div v-for="(pair, idx) in state.added" :key="idx" class="added-block">
        <div class="kv-row">
          <NInput
            v-model:value="pair.key"
            :disabled="disabled"
            :status="!pair.key.trim() && (pair.value !== '' || pair.allowEmpty) ? 'error' : undefined"
            placeholder="Header 名称（不区分大小写）"
          />
          <NInput
            v-model:value="pair.value"
            type="password"
            show-password-on="click"
            :disabled="disabled"
            :status="pair.key.trim() && pair.value === '' && !pair.allowEmpty ? 'error' : undefined"
            placeholder="Header 值（只写不读）"
          />
          <NButton
            size="small"
            quaternary
            type="error"
            :disabled="disabled"
            aria-label="移除新增行"
            @click="removePair(idx)"
          >
            <template #icon><NIcon :component="Trash2" aria-hidden="true" /></template>
          </NButton>
        </div>
        <div class="empty-opt-row">
          <NCheckbox v-model:checked="pair.allowEmpty" :disabled="disabled">
            允许提交空值
          </NCheckbox>
          <span
            v-if="pair.key.trim() && pair.value === '' && !pair.allowEmpty"
            class="row-err"
          >
            请填写值或勾选“允许提交空值”
          </span>
        </div>
      </div>

      <div>
        <NButton size="small" secondary :disabled="disabled" @click="addPair">
          <template #icon><NIcon :component="Plus" aria-hidden="true" /></template>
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

.existing-row,
.added-block {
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
  gap: 6px;
}

.kv-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) auto;
  gap: 8px;
  align-items: center;
}

.empty-opt-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
  font-size: 12px;
}

.row-err {
  color: var(--zfrp-danger);
}

@media (max-width: 540px) {
  .kv-row {
    grid-template-columns: 1fr;
  }
}
</style>
