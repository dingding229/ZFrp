<script setup lang="ts">
import { ArrowLeft, KeyRound, Lock, Moon, Sun } from 'lucide-vue-next'
import { NAlert, NButton, NCard, NForm, NFormItem, NIcon, NInput, useMessage, type FormInst, type FormRules } from 'naive-ui'
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, createTimeoutSignal, isApiError, unwrap } from '@/api/client'
import { ErrorAlert } from '@/components'
import { sanitizeRedirect } from '@/utils/redirect'
import { useSessionStore } from '@/stores/session'
import { useThemeStore } from '@/stores/theme'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const theme = useThemeStore()
const message = useMessage()

const formRef = ref<FormInst | null>(null)
const checking = ref(false)
const submitting = ref(false)
const needsTotp = ref(false)
const loadError = ref<unknown>(null)
const error = ref<unknown>(null)

const sessionNotice = computed(() => {
  const kind = route.query.notice
  if (kind === 'import_uncertain') {
    return {
      title: '提交结果未知',
      text: '提交结果未知，请登录后先核对实例和隧道',
    }
  }
  if (kind === 'import_draft_lost') {
    return {
      title: '登录已失效',
      text: '登录已失效，未提交的导入内容需要重新填写',
    }
  }
  return null
})

const form = reactive({
  username: '',
  password: '',
  totp_code: '',
})

const rules: FormRules = {
  username: [{ required: true, message: '请输入用户名', trigger: ['blur', 'input'] }],
  password: [{ required: true, message: '请输入密码', trigger: ['blur', 'input'] }],
  totp_code: [
    {
      validator: (_rule, value: string) => {
        if (!needsTotp.value) return true
        return value.trim().length > 0
      },
      message: '请输入 6 位验证码或一次性恢复码',
      trigger: ['blur', 'input'],
    },
  ],
}

async function ensureInitialized() {
  checking.value = true
  loadError.value = null
  const { signal, cleanup } = createTimeoutSignal()
  try {
    const res = await unwrap(api.GET('/auth/setup', { signal }), { skipUnauthorizedRedirect: true })
    session.initialized = res.initialized
    if (!res.initialized) {
      await router.replace({ name: 'setup' })
    }
  } catch (err) {
    // 501 或请求超时时展示可重试提示，不阻塞用户查看
    loadError.value = err
  } finally {
    cleanup()
    checking.value = false
  }
}

async function handleSubmit() {
  error.value = null
  try {
    await formRef.value?.validate()
  } catch {
    return
  }

  submitting.value = true
  try {
    const body = needsTotp.value
      ? {
          username: form.username.trim(),
          password: form.password,
          totp_code: form.totp_code.trim(),
        }
      : {
          username: form.username.trim(),
          password: form.password,
        }

    const me = await unwrap(
      api.POST('/auth/login', { body }),
      { skipUnauthorizedRedirect: true },
    )
    session.setAuthenticated(me)
    message.success('登录成功')
    const target = sanitizeRedirect(route.query.redirect)
    await router.replace(target)
  } catch (err) {
    if (isApiError(err) && err.code === 'totp_required') {
      needsTotp.value = true
      form.totp_code = ''
      error.value = null
      return
    }
    if (isApiError(err) && err.code === 'invalid_totp') {
      needsTotp.value = true
    }
    error.value = err
  } finally {
    submitting.value = false
  }
}

function resetToCredentials() {
  needsTotp.value = false
  form.totp_code = ''
  error.value = null
}

onMounted(() => {
  void ensureInitialized()
})
</script>

<template>
  <div class="auth-page">
    <header class="auth-topbar">
      <div class="auth-brand">
        <span class="brand-mark" aria-hidden="true">ZF</span>
        <span class="brand-name">ZFrp</span>
      </div>
      <NButton
        quaternary
        class="touch-target"
        :aria-label="theme.isDark ? '切换到浅色模式' : '切换到深色模式'"
        @click="theme.toggle()"
      >
        <template #icon>
          <NIcon :component="theme.isDark ? Sun : Moon" :size="18" aria-hidden="true" />
        </template>
      </NButton>
    </header>

    <main class="auth-main">
      <NCard class="auth-card">
        <div class="auth-head">
          <div class="auth-title-row">
            <NIcon :component="needsTotp ? KeyRound : Lock" :size="20" aria-hidden="true" />
            <h1>{{ needsTotp ? '两步验证' : '登录 ZFrp' }}</h1>
          </div>
          <p class="auth-desc">
            {{
              needsTotp
                ? '此账号已开启两步验证，请输入身份验证器中的 6 位数字验证码或一次性恢复码。'
                : '请使用管理员账号登录运维管理面板。'
            }}
          </p>
        </div>

        <ErrorAlert :error="loadError" retryable @retry="ensureInitialized" />
        <NAlert v-if="sessionNotice" type="warning" :title="sessionNotice.title" style="margin-bottom: 14px">
          {{ sessionNotice.text }}
        </NAlert>
        <ErrorAlert :error="error" />

        <NForm
          ref="formRef"
          :model="form"
          :rules="rules"
          label-placement="top"
          @submit.prevent="handleSubmit"
        >
          <template v-if="!needsTotp">
            <NFormItem
              label="用户名"
              path="username"
              :label-props="{ for: 'login-username' }"
            >
              <NInput
                v-model:value="form.username"
                placeholder="输入管理员用户名"
                :input-props="{ id: 'login-username', autocomplete: 'username' }"
                :disabled="submitting"
              />
            </NFormItem>

            <NFormItem
              label="密码"
              path="password"
              :label-props="{ for: 'login-password' }"
            >
              <NInput
                v-model:value="form.password"
                type="password"
                show-password-on="click"
                placeholder="输入管理员密码"
                :input-props="{ id: 'login-password', autocomplete: 'current-password' }"
                :disabled="submitting"
              />
            </NFormItem>
          </template>

          <template v-else>
            <NFormItem
              label="验证码或恢复码"
              path="totp_code"
              :label-props="{ for: 'login-totp' }"
            >
              <NInput
                v-model:value="form.totp_code"
                placeholder="6 位数字验证码或恢复码"
                autofocus
                class="mono"
                :input-props="{ id: 'login-totp', autocomplete: 'one-time-code' }"
                :disabled="submitting"
              />
            </NFormItem>
          </template>

          <div class="auth-actions">
            <NButton
              type="primary"
              attr-type="submit"
              block
              size="large"
              :loading="submitting"
              class="submit-btn"
            >
              {{ needsTotp ? '验证并登录' : '登录' }}
            </NButton>

            <NButton
              v-if="needsTotp"
              quaternary
              block
              :disabled="submitting"
              @click="resetToCredentials"
            >
              <template #icon>
                <NIcon :component="ArrowLeft" aria-hidden="true" />
              </template>
              返回重新输入账号密码
            </NButton>
          </div>
        </NForm>
      </NCard>
    </main>
  </div>
</template>

<style scoped>
.auth-page {
  min-height: 100vh;
  display: flex;
  flex-direction: column;
  background-color: var(--zfrp-bg);
}

.auth-topbar {
  height: 56px;
  padding: 0 16px;
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.auth-brand {
  display: inline-flex;
  align-items: center;
  gap: 10px;
}

.brand-mark {
  width: 30px;
  height: 30px;
  border-radius: 6px;
  background-color: var(--zfrp-accent);
  color: #ffffff;
  font-size: 13px;
  font-weight: 700;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}

.brand-name {
  font-size: 15px;
  font-weight: 700;
  color: var(--zfrp-text);
}

.auth-main {
  flex: 1;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 16px 12px 32px;
}

.auth-card {
  width: min(400px, 100%);
}

.auth-head {
  margin-bottom: 16px;
}

.auth-title-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.auth-title-row h1 {
  margin: 0;
  font-size: 19px;
  font-weight: 600;
  color: var(--zfrp-text);
}

.auth-desc {
  margin: 6px 0 0;
  font-size: 13px;
  line-height: 1.5;
  color: var(--zfrp-text-muted);
}

.auth-actions {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-top: 8px;
}

.submit-btn {
  min-height: 44px;
}
</style>
