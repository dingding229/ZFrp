<script setup lang="ts">
import { AlertTriangle } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCheckbox,
  NIcon,
  NModal,
  NSpace,
  NTag,
  useMessage,
} from 'naive-ui'
import { computed, ref, watch } from 'vue'
import { api, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert, StatusBadge } from '@/components'
import { SUPPORT_META } from './releaseMeta'

type FrpRelease = Schemas['FrpRelease']
type InstanceItem = Schemas['Instance']
type NodeItem = Schemas['Node']

const props = defineProps<{
  show: boolean
  release: FrpRelease | null
  instances: InstanceItem[]
  nodesMap: Record<string, NodeItem>
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  created: [job: Schemas['UpgradeJob']]
}>()

const message = useMessage()
const step = ref<'select' | 'confirm'>('select')
const selectedIds = ref<string[]>([])
const allowUntestedChecked = ref(false)
const submitting = ref(false)
const error = ref<unknown>(null)

function isInstanceOnline(ins: InstanceItem): boolean {
  const node = props.nodesMap[ins.node_id]
  if (node) return node.online
  return ins.state !== 'unknown'
}

function platformSupported(ins: InstanceItem): boolean {
  if (!props.release || props.release.platforms.length === 0) return true
  const node = props.nodesMap[ins.node_id]
  if (!node) return true
  const platform = `${node.os}/${node.arch}`
  return props.release.platforms.includes(platform)
}

function isSelectable(ins: InstanceItem): boolean {
  return isInstanceOnline(ins) && !ins.deleting && platformSupported(ins)
}

const selectableInstances = computed(() => props.instances.filter(isSelectable))
const selectedInstances = computed(() =>
  props.instances.filter((ins) => selectedIds.value.includes(ins.id)),
)
const hasFrpsSelected = computed(() => selectedInstances.value.some((ins) => ins.kind === 'frps'))
const needsUntestedConfirm = computed(
  () => props.release?.support === 'untested' || Boolean(props.release?.prerelease),
)

const canProceedToConfirm = computed(() => selectedIds.value.length > 0)
const canSubmit = computed(
  () =>
    selectedIds.value.length > 0 &&
    (!needsUntestedConfirm.value || allowUntestedChecked.value),
)

watch(
  () => [props.show, props.release] as const,
  ([open, rel]) => {
    if (!open || !rel) return
    step.value = 'select'
    error.value = null
    allowUntestedChecked.value = false
    // 默认勾选在线且当前版本不同于目标版本的实例，方便批量切换
    selectedIds.value = props.instances
      .filter((ins) => isSelectable(ins) && ins.desired_version !== rel.version)
      .map((ins) => ins.id)
  },
)

function toggleInstance(id: string, checked: boolean) {
  if (checked) {
    if (!selectedIds.value.includes(id)) {
      selectedIds.value = [...selectedIds.value, id]
    }
  } else {
    selectedIds.value = selectedIds.value.filter((item) => item !== id)
  }
}

function selectAllOnline() {
  selectedIds.value = selectableInstances.value.map((ins) => ins.id)
}

function clearSelection() {
  selectedIds.value = []
}

async function submitUpgrade() {
  if (!props.release || !canSubmit.value || submitting.value) return
  submitting.value = true
  error.value = null
  try {
    const job = await unwrap(
      api.POST('/upgrades', {
        body: {
          version: props.release.version,
          instance_ids: selectedIds.value,
          allow_untested: needsUntestedConfirm.value ? allowUntestedChecked.value : false,
        },
      }),
    )
    message.success(`已创建版本切换任务（目标 v${props.release.version}）`)
    emit('update:show', false)
    emit('created', job)
  } catch (err) {
    error.value = err
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <NModal
    :show="show"
    preset="card"
    :title="
      release
        ? step === 'select'
          ? `选择要切换到 v${release.version} 的实例`
          : `确认切换到 frp v${release.version}`
        : '切换版本'
    "
    :mask-closable="!submitting"
    :closable="!submitting"
    style="width: min(680px, calc(100vw - 24px))"
    @update:show="(val) => !val && !submitting && emit('update:show', false)"
  >
    <div v-if="release" class="upgrade-modal-body">
      <ErrorAlert :error="error" />

      <div class="release-summary-bar">
        <span class="mono">目标版本：v{{ release.version }}</span>
        <NTag :type="SUPPORT_META[release.support].type" size="small">
          {{ SUPPORT_META[release.support].label }}
        </NTag>
        <NTag v-if="release.prerelease" type="warning" size="small">预发布版本</NTag>
      </div>

      <template v-if="step === 'select'">
        <div class="select-toolbar">
          <span class="select-hint">
            已选 {{ selectedIds.length }} / {{ instances.length }} 个实例（离线或不兼容平台不可选）
          </span>
          <NSpace size="small">
            <NButton size="small" secondary :disabled="selectableInstances.length === 0" @click="selectAllOnline">
              全选可用
            </NButton>
            <NButton size="small" quaternary :disabled="selectedIds.length === 0" @click="clearSelection">
              清空
            </NButton>
          </NSpace>
        </div>

        <div v-if="instances.length === 0" class="empty-instances">
          当前暂无任何 frps / frpc 实例，请先创建实例后再进行版本管理。
        </div>

        <div v-else class="instance-pick-list">
          <label
            v-for="ins in instances"
            :key="ins.id"
            class="instance-pick-row"
            :class="{ 'instance-pick-disabled': !isSelectable(ins) }"
          >
            <NCheckbox
              :checked="selectedIds.includes(ins.id)"
              :disabled="!isSelectable(ins)"
              @update:checked="(checked) => toggleInstance(ins.id, checked)"
            />
            <div class="instance-pick-main">
              <div class="instance-pick-title">
                <NTag size="small" :bordered="false">{{ ins.kind }}</NTag>
                <strong>{{ ins.name }}</strong>
                <span class="instance-node-name">· {{ ins.node_name }}</span>
                <span v-if="nodesMap[ins.node_id]" class="mono instance-platform">
                  ({{ nodesMap[ins.node_id]?.os }}/{{ nodesMap[ins.node_id]?.arch }})
                </span>
              </div>
              <div class="instance-pick-meta">
                <span class="mono">
                  当前：{{ ins.version || ins.desired_version || '未知' }}
                  <template v-if="ins.desired_version === release.version">（已是目标版本）</template>
                </span>
                <StatusBadge kind="instance" :value="ins.state" />
                <NTag v-if="!isInstanceOnline(ins)" size="small" type="warning">
                  节点离线，不可选
                </NTag>
                <NTag v-else-if="!platformSupported(ins)" size="small" type="error">
                  目标版本不支持该平台
                </NTag>
              </div>
            </div>
          </label>
        </div>
      </template>

      <template v-else>
        <NAlert type="warning" title="操作确认：切换版本将短暂中断隧道连接">
          <template #icon>
            <NIcon :component="AlertTriangle" />
          </template>
          <ul class="warning-list">
            <li>以下每个实例在切换时都会重启对应 frp 进程，所承载的隧道将短暂断开。</li>
            <li v-if="hasFrpsSelected">
              您选择了 <strong>frps 服务端</strong> 实例，切换期间所有连接到该 frps 的客户端隧道均会短暂重连。
            </li>
            <li>切换采用逐个实例校验与健康检查；若新版本启动失败，agent 将自动回退到原版本与旧配置。</li>
          </ul>
        </NAlert>

        <div class="affected-section">
          <div class="affected-title">
            受影响的实例清单（共 {{ selectedInstances.length }} 个）：
          </div>
          <div class="affected-list">
            <div v-for="ins in selectedInstances" :key="ins.id" class="affected-item">
              <div class="affected-item-left">
                <NTag size="small" :bordered="false">{{ ins.kind }}</NTag>
                <strong>{{ ins.name }}</strong>
                <span class="affected-node">（节点：{{ ins.node_name }}）</span>
              </div>
              <span class="mono affected-ver">
                {{ ins.version || ins.desired_version || '未知' }} → v{{ release.version }}
              </span>
            </div>
          </div>
        </div>

        <div v-if="needsUntestedConfirm" class="untested-confirm">
          <NCheckbox v-model:checked="allowUntestedChecked">
            我已知晓 v{{ release.version }}
            {{ release.prerelease ? '属于预发布版本' : '尚未经过完整兼容测试' }}，确认继续切换
          </NCheckbox>
        </div>
      </template>
    </div>

    <template #footer>
      <NSpace justify="end">
        <NButton :disabled="submitting" @click="emit('update:show', false)">取消</NButton>
        <template v-if="step === 'select'">
          <NButton
            type="primary"
            :disabled="!canProceedToConfirm"
            @click="step = 'confirm'"
          >
            下一步：确认受影响实例（{{ selectedIds.length }}）
          </NButton>
        </template>
        <template v-else>
          <NButton :disabled="submitting" @click="step = 'select'">上一步</NButton>
          <NButton
            type="warning"
            :loading="submitting"
            :disabled="!canSubmit"
            @click="submitUpgrade"
          >
            确认开始切换（v{{ release?.version }}）
          </NButton>
        </template>
      </NSpace>
    </template>
  </NModal>
</template>

<style scoped>
.upgrade-modal-body {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.release-summary-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  font-size: 13.5px;
}

.select-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.select-hint {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.empty-instances {
  padding: 20px;
  border: 1px dashed var(--zfrp-border);
  border-radius: 6px;
  text-align: center;
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.instance-pick-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-height: 46vh;
  overflow-y: auto;
  padding-right: 2px;
}

.instance-pick-row {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 10px 12px;
  border: 1px solid var(--zfrp-border);
  border-radius: 6px;
  background-color: var(--zfrp-surface);
  cursor: pointer;
}

.instance-pick-row:hover:not(.instance-pick-disabled) {
  border-color: var(--zfrp-accent);
}

.instance-pick-disabled {
  opacity: 0.65;
  cursor: not-allowed;
}

.instance-pick-main {
  flex: 1 1 auto;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.instance-pick-title {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  font-size: 13.5px;
}

.instance-node-name,
.instance-platform {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.instance-pick-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.warning-list {
  margin: 0;
  padding-left: 18px;
  line-height: 1.6;
}

.affected-section {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.affected-title {
  font-size: 13px;
  font-weight: 600;
}

.affected-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  max-height: 36vh;
  overflow-y: auto;
}

.affected-item {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px 12px;
  padding: 8px 10px;
  border: 1px solid var(--zfrp-border);
  border-radius: 6px;
  background-color: var(--zfrp-surface-muted);
  font-size: 13px;
}

.affected-item-left {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.affected-node {
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.affected-ver {
  font-size: 12.5px;
  color: var(--zfrp-text);
}

.untested-confirm {
  padding: 10px 12px;
  border: 1px solid var(--zfrp-warning);
  border-radius: 6px;
  background-color: var(--zfrp-surface-muted);
}
</style>
