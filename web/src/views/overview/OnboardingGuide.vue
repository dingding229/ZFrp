<script setup lang="ts">
import { ArrowRight, CheckCircle2, Circle, Compass, Wifi } from 'lucide-vue-next'
import { NButton, NCard, NIcon, NTag } from 'naive-ui'
import { computed, ref, watch } from 'vue'
import { useRouter, type RouteLocationRaw } from 'vue-router'

export interface OnboardingKnown {
  nodes: boolean
  frps: boolean
  frpc: boolean
  tunnels: boolean
}

const props = defineProps<{
  nodesTotal: number
  nodesOnline: number
  frpsTotal: number
  frpcTotal: number
  tunnelsTotal: number
  known: OnboardingKnown
}>()

const router = useRouter()

interface GuideStep {
  key: string
  index: number
  title: string
  description: string
  nextHint: string
  known: boolean
  done: boolean
  statusText: string
  actionLabel: string
  to: RouteLocationRaw
}

const steps = computed<GuideStep[]>(() => [
  {
    key: 'enroll',
    index: 1,
    title: '接入节点',
    description: '创建一次性注册码并复制安装命令，在公网或内网设备上启动 agent。',
    nextHint:
      props.nodesTotal > 0 && props.nodesOnline === 0
        ? '已创建节点记录，请在设备上执行安装命令并等待上线。'
        : '完成后即可在该节点部署 frps 或将其连接到服务端。',
    known: props.known.nodes,
    done: props.known.nodes && props.nodesTotal > 0 && props.nodesOnline > 0,
    statusText: !props.known.nodes
      ? '状态未知'
      : props.nodesTotal === 0
        ? '未接入'
        : props.nodesOnline > 0
          ? `已上线 ${props.nodesOnline}/${props.nodesTotal}`
          : `已注册 ${props.nodesTotal} 台（等待上线）`,
    actionLabel: props.known.nodes && props.nodesTotal === 0 ? '创建注册码' : '管理设备',
    to: {
      name: 'devices',
      query: props.known.nodes && props.nodesTotal === 0 ? { action: 'enroll' } : undefined,
    },
  },
  {
    key: 'frps',
    index: 2,
    title: '新建服务端（frps）',
    description: '在公网节点（frps 或 hybrid）上配置监听端口、公网地址与允许端口范围。',
    nextHint: '创建后即可让内网设备通过该服务端建立连接。',
    known: props.known.frps,
    done: props.known.frps && props.frpsTotal > 0,
    statusText: !props.known.frps
      ? '状态未知'
      : props.frpsTotal > 0
        ? `已创建 ${props.frpsTotal} 台`
        : '未创建',
    actionLabel: props.known.frps && props.frpsTotal === 0 ? '新建 frps' : '查看 frps',
    to: {
      name: 'frps',
      query: props.known.frps && props.frpsTotal === 0 ? { action: 'create' } : undefined,
    },
  },
  {
    key: 'frpc',
    index: 3,
    title: '连接设备（frpc）',
    description: '为内网设备（frpc 或 hybrid）绑定一台已创建的 frps 服务端。',
    nextHint: '连接下发并生效后，即可在这条连接上创建隧道。',
    known: props.known.frpc,
    done: props.known.frpc && props.frpcTotal > 0,
    statusText: !props.known.frpc
      ? '状态未知'
      : props.frpcTotal > 0
        ? `已连接 ${props.frpcTotal} 个`
        : '未连接',
    actionLabel: props.known.frpc && props.frpcTotal === 0 ? '连接 frps' : '查看连接',
    to: {
      name: 'devices',
      query:
        props.known.frpc && props.frpcTotal === 0 ? { action: 'connect' } : { tab: 'frpc' },
    },
  },
  {
    key: 'tunnel',
    index: 4,
    title: '新建隧道并访问',
    description: '选择协议类型、配置本地服务端口并检查冲突，保存后即可复制访问地址。',
    nextHint: 'stcp / sudp / xtcp 类型还需在同一 frps 的访问端设备创建访问端。',
    known: props.known.tunnels,
    done: props.known.tunnels && props.tunnelsTotal > 0,
    statusText: !props.known.tunnels
      ? '状态未知'
      : props.tunnelsTotal > 0
        ? `已创建 ${props.tunnelsTotal} 条`
        : '未创建',
    actionLabel: props.known.tunnels && props.tunnelsTotal === 0 ? '新建隧道' : '管理隧道',
    to: {
      name: 'tunnels',
      query: props.known.tunnels && props.tunnelsTotal === 0 ? { action: 'create' } : undefined,
    },
  },
])

const anyKnown = computed(() => Object.values(props.known).some(Boolean))
const allKnown = computed(() => Object.values(props.known).every(Boolean))
const allDone = computed(() => allKnown.value && steps.value.every((s) => s.done))
const currentStep = computed(() => steps.value.find((s) => s.known && !s.done) ?? null)
const collapsed = ref(false)
const userToggled = ref(false)

watch(
  allDone,
  (done) => {
    if (!userToggled.value) {
      collapsed.value = done
    }
  },
  { immediate: true },
)

function toggleCollapsed() {
  userToggled.value = true
  collapsed.value = !collapsed.value
}
</script>

<template>
  <NCard size="small" class="onboarding-card">
    <template #header>
      <div class="onboarding-header">
        <div class="onboarding-title-wrap">
          <NIcon :component="Compass" :size="18" aria-hidden="true" />
          <span class="onboarding-title">快速上手流程</span>
          <NTag
            v-if="anyKnown && (allDone || currentStep)"
            size="small"
            :type="allDone ? 'success' : 'info'"
            :bordered="false"
          >
            <template #icon>
              <NIcon :component="allDone ? CheckCircle2 : Wifi" aria-hidden="true" />
            </template>
            {{ allDone ? '已完成基础配置' : `当前第 ${currentStep?.index ?? 1} 步` }}
          </NTag>
          <NTag v-else-if="anyKnown && !allKnown" size="small" :bordered="false">
            部分状态未知
          </NTag>
        </div>
        <NButton size="small" quaternary @click="toggleCollapsed">
          {{ collapsed ? '展开引导' : '收起' }}
        </NButton>
      </div>
    </template>

    <div v-if="!collapsed" class="onboarding-body">
      <div v-if="currentStep" class="next-step-banner" role="status">
        <span class="next-step-label">下一步建议：</span>
        <span>
          第 {{ currentStep.index }} 步「{{ currentStep.title }}」— {{ currentStep.nextHint }}
        </span>
      </div>

      <div class="steps-grid">
        <div
          v-for="step in steps"
          :key="step.key"
          class="step-item"
          :class="{
            'step-item-active': currentStep?.key === step.key,
            'step-item-done': step.done,
          }"
        >
          <div class="step-top">
            <div class="step-heading">
              <NIcon
                :component="step.done ? CheckCircle2 : Circle"
                :size="18"
                class="step-icon"
                :class="{ 'step-icon-done': step.done }"
                aria-hidden="true"
              />
              <span class="step-name">{{ step.index }}. {{ step.title }}</span>
            </div>
            <NTag
              size="small"
              :type="
                !step.known
                  ? 'default'
                  : step.done
                    ? 'success'
                    : currentStep?.key === step.key
                      ? 'info'
                      : 'default'
              "
              :bordered="false"
            >
              {{ step.statusText }}
            </NTag>
          </div>
          <p class="step-desc">{{ step.description }}</p>
          <div class="step-action">
            <NButton
              size="small"
              :type="currentStep?.key === step.key ? 'primary' : 'default'"
              secondary
              @click="router.push(step.to)"
            >
              {{ step.actionLabel }}
              <template #icon>
                <NIcon :component="ArrowRight" aria-hidden="true" />
              </template>
            </NButton>
          </div>
        </div>
      </div>
    </div>
  </NCard>
</template>

<style scoped>
.onboarding-card {
  margin-bottom: 16px;
}

.onboarding-header {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.onboarding-title-wrap {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.onboarding-title {
  font-size: 15px;
  font-weight: 600;
}

.onboarding-body {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.next-step-banner {
  padding: 10px 12px;
  border-radius: 6px;
  background-color: var(--zfrp-surface-muted);
  border: 1px solid var(--zfrp-border);
  font-size: 13px;
  line-height: 1.5;
  color: var(--zfrp-text);
}

.next-step-label {
  font-weight: 600;
  color: var(--zfrp-accent);
}

.steps-grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 12px;
}

@media (max-width: 1100px) {
  .steps-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

@media (max-width: 640px) {
  .steps-grid {
    grid-template-columns: 1fr;
  }
}

.step-item {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 12px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface);
  min-width: 0;
}

.step-item-active {
  border-color: var(--zfrp-accent);
}

.step-top {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
}

.step-heading {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-weight: 600;
  font-size: 14px;
}

.step-icon {
  color: var(--zfrp-text-muted);
  flex-shrink: 0;
}

.step-icon-done {
  color: var(--zfrp-success);
}

.step-desc {
  margin: 0;
  font-size: 12.5px;
  line-height: 1.5;
  color: var(--zfrp-text-muted);
  flex: 1 1 auto;
}

.step-action {
  display: flex;
  justify-content: flex-start;
  padding-top: 2px;
}
</style>
