<script setup lang="ts">
import { Moon, ShieldCheck, Sun } from 'lucide-vue-next'
import { NButton, NCard, NForm, NFormItem, NIcon, NInput, NSpin, useMessage, type FormInst, type FormRules } from 'naive-ui'
import { onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { api, createTimeoutSignal, getFieldErrors, isApiError, unwrap } from '@/api/client'
import { ErrorAlert } from '@/components'
import { useSessionStore } from '@/stores/session'
import { useThemeStore } from '@/stores/theme'
import { adminPasswordLengthMessage, adminPasswordPlaceholder, isAdminPasswordLengthValid } from '@/utils/adminPassword'

const router = useRouter()
const session = useSessionStore()
const theme = useThemeStore()
const message = useMessage()

const formRef = ref<FormInst | null>(null)
const checking = ref(true)
const submitting = ref(false)
const loadError = ref<unknown>(null)
const submitError = ref<unknown>(null)

const form = reactive({
  setup_token: '',
  username: 'admin',
  password: '',
  confirm_password: '',
})

const serverFieldErrors = ref<Record<string, string>>({})

const rules: FormRules = {
  setup_token: [{ required: true, message: '请输入初始化码', trigger: ['blur', 'input'] }],
  username: [
    { required: true, message: '请输入管理员用户名', trigger: ['blur', 'input'] },
    { min: 1, max: 64, message: '用户名长度需在 1 到 64 个字符之间', trigger: ['blur', 'input'] },
  ],
  password: [
    { required: true, message: '请输入密码', trigger: ['blur', 'input'] },
    {
      validator: (_rule, value: string) => isAdminPasswordLengthValid(value),
      message: adminPasswordLengthMessage,
      trigger: ['blur', 'input'],
    },
  ],
  confirm_password: [
    { required: true, message: '请再次输入密码', trigger: ['blur', 'input'] },
    {
      validator: (_rule, value: string) => value === form.password,
      message: '两次输入的密码不一致',
      trigger: ['blur', 'input'],
    },
  ],
}

async function checkStatus() {
  checking.value = true
  loadError.value = null
  const { signal, cleanup } = createTimeoutSignal()
  try {
    const res = await unwrap(api.GET('/auth/setup', { signal }), { skipUnauthorizedRedirect: true })
    session.initialized = res.initialized
    if (res.initialized) {
      await router.replace({ name: 'login' })
      return
    }
  } catch (err) {
    loadError.value = err
  } finally {
    cleanup()
    checking.value = false
  }
}

async function handleSubmit() {
  submitError.value = null
  serverFieldErrors.value = {}
  try {
    await formRef.value?.validate()
  } catch {
    return
  }

  submitting.value = true
  try {
    const me = await unwrap(
      api.POST('/auth/setup', {
        body: {
          setup_token: form.setup_token.trim(),
          username: form.username.trim(),
          password: form.password,
        },
      }),
      { skipUnauthorizedRedirect: true },
    )
    session.setAuthenticated(me)
    message.success('管理员创建成功，已登录')
    await router.replace({ name: 'overview' })
  } catch (err) {
    submitError.value = err
    serverFieldErrors.value = getFieldErrors(err)
    if (isApiError(err) && err.code === 'already_initialized') {
      session.initialized = true
      setTimeout(() => {
        void router.replace({ name: 'login' })
      }, 1200)
    }
  } finally {
    submitting.value = false
  }
}

onMounted(() => {
  void checkStatus()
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
            <NIcon :component="ShieldCheck" :size="20" aria-hidden="true" />
            <h1>初始化管理员</h1>
          </div>
          <p class="auth-desc">
            首次使用需创建唯一管理员账号。初始化码可在面板启动日志或环境变量
            <code class="mono">ZFRP_SETUP_TOKEN</code> 中查看。
          </p>
        </div>

        <NSpin :show="checking">
          <ErrorAlert :error="loadError" retryable @retry="checkStatus" />
          <ErrorAlert :error="submitError" />

          <NForm
            ref="formRef"
            :model="form"
            :rules="rules"
            label-placement="top"
            @submit.prevent="handleSubmit"
          >
            <NFormItem
              label="初始化码"
              path="setup_token"
              :label-props="{ for: 'setup-token' }"
              :validation-status="serverFieldErrors.setup_token ? 'error' : undefined"
              :feedback="serverFieldErrors.setup_token"
            >
              <NInput
                v-model:value="form.setup_token"
                placeholder="输入启动日志中的初始化码"
                :input-props="{ id: 'setup-token', autocomplete: 'one-time-code' }"
                :disabled="submitting || !!loadError"
              />
            </NFormItem>

            <NFormItem
              label="管理员用户名"
              path="username"
              :label-props="{ for: 'setup-username' }"
              :validation-status="serverFieldErrors.username ? 'error' : undefined"
              :feedback="serverFieldErrors.username"
            >
              <NInput
                v-model:value="form.username"
                placeholder="例如 admin"
                :input-props="{ id: 'setup-username', autocomplete: 'username' }"
                :disabled="submitting || !!loadError"
              />
            </NFormItem>

            <NFormItem
              label="管理员密码"
              path="password"
              :label-props="{ for: 'setup-password' }"
              :validation-status="serverFieldErrors.password ? 'error' : undefined"
              :feedback="serverFieldErrors.password"
            >
              <NInput
                v-model:value="form.password"
                type="password"
                show-password-on="click"
                :placeholder="adminPasswordPlaceholder"
                :input-props="{ id: 'setup-password', autocomplete: 'new-password' }"
                :disabled="submitting || !!loadError"
              />
            </NFormItem>

            <NFormItem
              label="确认密码"
              path="confirm_password"
              :label-props="{ for: 'setup-confirm-password' }"
            >
              <NInput
                v-model:value="form.confirm_password"
                type="password"
                show-password-on="click"
                placeholder="再次输入密码"
                :input-props="{ id: 'setup-confirm-password', autocomplete: 'new-password' }"
                :disabled="submitting || !!loadError"
              />
            </NFormItem>

            <NButton
              type="primary"
              attr-type="submit"
              block
              size="large"
              :loading="submitting"
              :disabled="checking || !!loadError"
              class="submit-btn"
            >
              创建管理员并进入面板
            </NButton>
          </NForm>
        </NSpin>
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
  width: min(420px, 100%);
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

.submit-btn {
  margin-top: 8px;
  min-height: 44px;
}
</style>
