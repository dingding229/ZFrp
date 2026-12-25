<script setup lang="ts">
import { AlertTriangle, Clock, RotateCcw, Save, ShieldCheck } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCard,
  NForm,
  NFormItem,
  NGi,
  NGrid,
  NIcon,
  NInput,
  NInputNumber,
  NSpace,
  NSpin,
  NSwitch,
  NTag,
  useMessage,
  type FormInst,
  type FormRules,
} from 'naive-ui'
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue'
import { api, getFieldErrors, unwrap } from '@/api/client'
import { ErrorAlert } from '@/components'
import { formatDateTime } from '@/utils/format'
import { getUtf8ByteLength, type BackupSchedule, type BackupScheduleUpdate } from './backupApi'

const message = useMessage()
const formRef = ref<FormInst | null>(null)

const loading = ref(false)
const saving = ref(false)
const loadError = ref<unknown>(null)
const saveError = ref<unknown>(null)
const fieldErrors = ref<Record<string, string>>({})

const original = ref<BackupSchedule | null>(null)
const scheduledSucceededCount = ref<number | null>(null)

const form = reactive({
  enabled: false,
  time_of_day: '02:00',
  interval_days: 1,
  keep_count: 7,
  passphrase: '',
  confirm_passphrase: '',
})

const TIME_PATTERN = /^([01]\d|2[0-3]):[0-5]\d$/

const rules: FormRules = {
  time_of_day: [
    { required: true, message: '请输入每日执行时间（HH:MM）', trigger: ['blur', 'input'] },
    {
      validator: (_rule, value: string) => TIME_PATTERN.test(value.trim()),
      message: '时间格式须为 24 小时制 HH:MM（例如 02:00）',
      trigger: ['blur', 'input'],
    },
  ],
  interval_days: [
    { type: 'number', required: true, min: 1, max: 30, message: '间隔范围为 1 至 30 天', trigger: 'blur' },
  ],
  keep_count: [
    { type: 'number', required: true, min: 1, max: 365, message: '保留份数范围为 1 至 365 份', trigger: 'blur' },
  ],
  passphrase: [
    {
      validator: (_rule, value: string) => {
        const mustProvide = form.enabled && !original.value?.has_passphrase
        if (!value) return !mustProvide
        return [...value].length >= 10 && getUtf8ByteLength(value) <= 4096
      },
      message:
        '首次启用定时备份时必须设置口令；口令至少 10 个字符且不超过 4096 字节',
      trigger: ['blur', 'input'],
    },
  ],
  confirm_passphrase: [
    {
      validator: (_rule, value: string) => {
        if (!form.passphrase) return true
        return value === form.passphrase
      },
      message: '两次输入的定时备份口令不一致',
      trigger: ['blur', 'input'],
    },
  ],
}

const isKeepCountReduced = computed(() => {
  if (!original.value) return false
  return form.keep_count < original.value.keep_count
})

const excessScheduledBackups = computed(() => {
  if (scheduledSucceededCount.value === null) return null
  return Math.max(0, scheduledSucceededCount.value - form.keep_count)
})

const hasChanges = computed(() => {
  const base = original.value
  if (!base) return false
  return (
    form.enabled !== base.enabled ||
    form.time_of_day.trim() !== base.time_of_day ||
    form.interval_days !== base.interval_days ||
    form.keep_count !== base.keep_count ||
    form.passphrase.length > 0
  )
})

function clearSecrets() {
  form.passphrase = ''
  form.confirm_passphrase = ''
}

function applySchedule(data: BackupSchedule) {
  original.value = { ...data }
  form.enabled = data.enabled
  form.time_of_day = data.time_of_day
  form.interval_days = data.interval_days
  form.keep_count = data.keep_count
  clearSecrets()
}

async function fetchScheduledCount() {
  try {
    let page = 1
    let count = 0
    let totalPages = 1
    while (page <= totalPages && page <= 10) {
      const res = await unwrap(
        api.GET('/backups', {
          params: { query: { page, page_size: 100 } },
        }),
      )
      for (const item of res.items) {
        if (item.trigger === 'scheduled' && item.status === 'succeeded') {
          count += 1
        }
      }
      totalPages = Math.max(1, Math.ceil(res.total / res.page_size))
      page += 1
    }
    scheduledSucceededCount.value = count
  } catch {
    // 统计失败不阻断定时设置加载
    scheduledSucceededCount.value = null
  }
}

async function fetchSchedule() {
  loading.value = true
  loadError.value = null
  try {
    const [scheduleData] = await Promise.all([
      unwrap(api.GET('/backup-schedule')),
      fetchScheduledCount(),
    ])
    applySchedule(scheduleData)
  } catch (err) {
    loadError.value = err
  } finally {
    loading.value = false
  }
}

function resetForm() {
  if (!original.value) return
  applySchedule(original.value)
  saveError.value = null
  fieldErrors.value = {}
}

async function handleSave() {
  saveError.value = null
  fieldErrors.value = {}
  try {
    await formRef.value?.validate()
  } catch {
    return
  }

  const body: BackupScheduleUpdate = {
    enabled: form.enabled,
    time_of_day: form.time_of_day.trim(),
    interval_days: form.interval_days,
    keep_count: form.keep_count,
  }
  if (form.passphrase.length > 0) {
    body.passphrase = form.passphrase
  }

  saving.value = true
  try {
    const updated = await unwrap(api.PUT('/backup-schedule', { body }))
    applySchedule(updated)
    message.success('定时备份设置已保存')
  } catch (err) {
    saveError.value = err
    fieldErrors.value = getFieldErrors(err)
  } finally {
    saving.value = false
  }
}

onMounted(() => {
  void fetchSchedule()
})

onUnmounted(() => {
  clearSecrets()
})

defineExpose({
  refresh: fetchSchedule,
  refreshCounts: fetchScheduledCount,
  clearSecrets,
})
</script>

<template>
  <NSpin :show="loading">
    <div class="schedule-panel">
      <ErrorAlert :error="loadError" retryable @retry="fetchSchedule" />
      <ErrorAlert :error="saveError" />

      <NForm
        v-if="original"
        ref="formRef"
        :model="form"
        :rules="rules"
        label-placement="top"
        @submit.prevent="handleSave"
      >
        <div class="schedule-stack">
          <NCard size="small" title="定时执行策略">
            <template #header-extra>
              <NTag
                size="small"
                :type="original.has_passphrase ? 'success' : 'warning'"
                bordered
              >
                <template #icon>
                  <NIcon :component="ShieldCheck" />
                </template>
                {{ original.has_passphrase ? '已配置加密口令' : '未配置加密口令' }}
              </NTag>
            </template>

            <div class="schedule-enable-row">
              <div class="schedule-enable-info">
                <label for="schedule-enabled" class="schedule-enable-label">启用定时备份</label>
                <p class="schedule-enable-hint">
                  按面板系统时区每日在指定时间检查并自动创建加密备份。
                </p>
              </div>
              <NSwitch
                id="schedule-enabled"
                v-model:value="form.enabled"
                :disabled="saving"
              />
            </div>

            <NGrid cols="1 s:2 m:3" :x-gap="16" responsive="screen" class="schedule-grid">
              <NGi>
                <NFormItem
                  label="执行周期（天）"
                  path="interval_days"
                  :label-props="{ for: 'schedule-interval-days' }"
                  :validation-status="fieldErrors.interval_days || fieldErrors.backup_schedule ? 'error' : undefined"
                  :feedback="fieldErrors.interval_days || '每隔 1–30 天执行一次'"
                >
                  <NInputNumber
                    v-model:value="form.interval_days"
                    :input-props="{ id: 'schedule-interval-days' }"
                    :min="1"
                    :max="30"
                    :precision="0"
                    style="width: 100%"
                    :disabled="saving"
                  />
                </NFormItem>
              </NGi>

              <NGi>
                <NFormItem
                  label="执行时间（HH:MM）"
                  path="time_of_day"
                  :label-props="{ for: 'schedule-time-of-day' }"
                  :validation-status="fieldErrors.time_of_day || fieldErrors.backup_schedule ? 'error' : undefined"
                  :feedback="fieldErrors.time_of_day || '24 小时制，例如 02:00'"
                >
                  <NInput
                    v-model:value="form.time_of_day"
                    placeholder="02:00"
                    :input-props="{ id: 'schedule-time-of-day' }"
                    class="mono"
                    :disabled="saving"
                  />
                </NFormItem>
              </NGi>

              <NGi>
                <NFormItem
                  label="保留定时备份份数"
                  path="keep_count"
                  :label-props="{ for: 'schedule-keep-count' }"
                  :validation-status="fieldErrors.keep_count || fieldErrors.backup_schedule ? 'error' : undefined"
                  :feedback="fieldErrors.keep_count || '最多保留 1–365 份成功的定时备份'"
                >
                  <NInputNumber
                    v-model:value="form.keep_count"
                    :input-props="{ id: 'schedule-keep-count' }"
                    :min="1"
                    :max="365"
                    :precision="0"
                    style="width: 100%"
                    :disabled="saving"
                  />
                </NFormItem>
              </NGi>
            </NGrid>

            <NAlert
              v-if="fieldErrors.backup_schedule"
              type="error"
              class="schedule-alert"
            >
              {{ fieldErrors.backup_schedule }}
            </NAlert>

            <NAlert
              v-if="isKeepCountReduced"
              type="warning"
              title="调小保留份数提醒"
              class="schedule-alert"
            >
              <template #icon>
                <NIcon :component="AlertTriangle" />
              </template>
              <template v-if="scheduledSucceededCount !== null && excessScheduledBackups !== null">
                <span v-if="excessScheduledBackups > 0">
                  保留份数从 {{ original.keep_count }} 份调小为 {{ form.keep_count }} 份后，当前已有的
                  <strong>{{ scheduledSucceededCount }}</strong> 份成功定时备份中，最旧的
                  <strong>{{ excessScheduledBackups }}</strong> 份将在下次定时备份完成后被自动删除
                  （手动备份、恢复前备份和迁移前备份不受此限制）。
                </span>
                <span v-else>
                  保留份数从 {{ original.keep_count }} 份调小为 {{ form.keep_count }} 份。当前仅有
                  <strong>{{ scheduledSucceededCount }}</strong> 份成功定时备份，暂不会删除现有旧备份（将删除
                  <strong>0</strong> 份）；未来超过 {{ form.keep_count }} 份后将自动删除超出部分的最旧定时备份。
                </span>
              </template>
              <template v-else>
                保留份数从 {{ original.keep_count }} 份调小为 {{ form.keep_count }} 份后，超出
                {{ form.keep_count }} 份的最旧定时备份将在下次定时备份完成后自动删除。
              </template>
            </NAlert>

            <div class="schedule-meta">
              <NIcon :component="Clock" :size="14" aria-hidden="true" />
              <span>上次执行时间：{{ formatDateTime(original.last_run_at, '尚未执行过') }}</span>
            </div>
          </NCard>

          <NCard size="small" title="定时备份加密口令（只写不读）">
            <NAlert type="info" class="schedule-passphrase-notice">
              口令经面板加密保存供定时任务使用，<strong>提交后不会回显，也无法查看原口令</strong>。
              请务必单独记录并妥善保管；忘记口令将无法从定时备份文件恢复。
            </NAlert>

            <NGrid cols="1 m:2" :x-gap="16" responsive="screen">
              <NGi>
                <NFormItem
                  :label="original.has_passphrase ? '更换定时备份口令（留空表示不修改）' : '设置定时备份口令'"
                  path="passphrase"
                  :label-props="{ for: 'schedule-passphrase' }"
                  :validation-status="fieldErrors.passphrase ? 'error' : undefined"
                  :feedback="
                    fieldErrors.passphrase ||
                    (original.has_passphrase
                      ? '已设置口令；留空将沿用原口令，输入新口令则覆盖'
                      : '至少 10 个字符，启用定时备份时必填')
                  "
                >
                  <NInput
                    v-model:value="form.passphrase"
                    type="password"
                    show-password-on="click"
                    :placeholder="
                      original.has_passphrase ? '留空保持原口令不变' : '请输入至少 10 位口令'
                    "
                    :input-props="{ id: 'schedule-passphrase', autocomplete: 'new-password' }"
                    :disabled="saving"
                  />
                </NFormItem>
              </NGi>

              <NGi>
                <NFormItem
                  label="确认新口令"
                  path="confirm_passphrase"
                  :label-props="{ for: 'schedule-passphrase-confirm' }"
                >
                  <NInput
                    v-model:value="form.confirm_passphrase"
                    type="password"
                    show-password-on="click"
                    :placeholder="form.passphrase ? '再次输入新口令' : '修改口令时需再次确认'"
                    :input-props="{
                      id: 'schedule-passphrase-confirm',
                      autocomplete: 'new-password',
                    }"
                    :disabled="saving || !form.passphrase"
                  />
                </NFormItem>
              </NGi>
            </NGrid>
          </NCard>

          <NSpace class="schedule-actions">
            <NButton
              type="primary"
              attr-type="submit"
              :loading="saving"
              :disabled="!hasChanges"
            >
              <template #icon>
                <NIcon :component="Save" />
              </template>
              保存定时设置
            </NButton>
            <NButton :disabled="saving || !hasChanges" @click="resetForm">
              <template #icon>
                <NIcon :component="RotateCcw" />
              </template>
              还原修改
            </NButton>
          </NSpace>
        </div>
      </NForm>
    </div>
  </NSpin>
</template>

<style scoped>
.schedule-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
  min-width: 0;
}

.schedule-stack {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.schedule-enable-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding-bottom: 14px;
  margin-bottom: 14px;
  border-bottom: 1px solid var(--zfrp-border);
}

.schedule-enable-info {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}

.schedule-enable-label {
  font-size: 14px;
  font-weight: 600;
  color: var(--zfrp-text);
  cursor: pointer;
}

.schedule-enable-hint {
  margin: 0;
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.schedule-grid {
  margin-top: 4px;
}

.schedule-alert {
  margin-top: 8px;
}

.schedule-meta {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  margin-top: 12px;
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.schedule-passphrase-notice {
  margin-bottom: 14px;
}

.schedule-actions {
  display: flex;
  flex-wrap: wrap;
}
</style>
