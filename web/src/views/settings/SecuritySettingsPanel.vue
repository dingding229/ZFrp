<script setup lang="ts">
import { KeyRound, Lock, ShieldAlert, ShieldCheck } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCard,
  NForm,
  NFormItem,
  NGrid,
  NGi,
  NIcon,
  NInput,
  NModal,
  NSpace,
  useMessage,
  type FormInst,
  type FormRules,
} from 'naive-ui'
import { computed, reactive, ref } from 'vue'
import { api, getFieldErrors, isApiError, unwrap, type Schemas } from '@/api/client'
import { CopyButton, ErrorAlert, StatusBadge } from '@/components'
import { useSessionStore } from '@/stores/session'
import { adminPasswordLengthMessage, adminPasswordPlaceholder, isAdminPasswordLengthValid } from '@/utils/adminPassword'

const emit = defineEmits<{
  sessionsInvalidated: []
}>()

const session = useSessionStore()
const message = useMessage()

// ---------- 修改密码 ----------
const pwdFormRef = ref<FormInst | null>(null)
const pwdSaving = ref(false)
const pwdError = ref<unknown>(null)
const pwdFieldErrors = ref<Record<string, string>>({})

const pwdForm = reactive({
  current_password: '',
  new_password: '',
  confirm_password: '',
})

const pwdRules: FormRules = {
  current_password: [{ required: true, message: '请输入当前密码', trigger: ['blur', 'input'] }],
  new_password: [
    { required: true, message: '请输入新密码', trigger: ['blur', 'input'] },
    {
      validator: (_rule, value: string) => isAdminPasswordLengthValid(value),
      message: adminPasswordLengthMessage,
      trigger: ['blur', 'input'],
    },
  ],
  confirm_password: [
    { required: true, message: '请再次输入新密码', trigger: ['blur', 'input'] },
    {
      validator: (_rule, value: string) => value === pwdForm.new_password,
      message: '两次输入的新密码不一致',
      trigger: ['blur', 'input'],
    },
  ],
}

async function handleChangePassword() {
  pwdError.value = null
  pwdFieldErrors.value = {}
  try {
    await pwdFormRef.value?.validate()
  } catch {
    return
  }

  pwdSaving.value = true
  try {
    await unwrap(
      api.POST('/auth/password', {
        body: {
          current_password: pwdForm.current_password,
          new_password: pwdForm.new_password,
        },
      }),
    )
    pwdForm.current_password = ''
    pwdForm.new_password = ''
    pwdForm.confirm_password = ''
    message.success('密码已更新，其他设备会话已失效')
    emit('sessionsInvalidated')
  } catch (err) {
    pwdError.value = err
    pwdFieldErrors.value = getFieldErrors(err)
  } finally {
    pwdSaving.value = false
  }
}

// ---------- 两步验证 ----------
const totpEnabled = computed(() => Boolean(session.me?.totp_enabled))

const setupModalOpen = ref(false)
const setupStep = ref<'password' | 'verify' | 'recovery'>('password')
const setupLoading = ref(false)
const setupError = ref<unknown>(null)
const setupPassword = ref('')
const setupData = ref<Schemas['TotpSetup'] | null>(null)
const qrDataUrl = ref('')
const verifyCode = ref('')
const recoveryCodes = ref<string[]>([])

const recoveryCodesText = computed(() => recoveryCodes.value.join('\n'))

function openEnableModal() {
  setupStep.value = 'password'
  setupPassword.value = ''
  setupData.value = null
  qrDataUrl.value = ''
  verifyCode.value = ''
  recoveryCodes.value = []
  setupError.value = null
  setupModalOpen.value = true
}

async function requestTotpSecret() {
  if (!setupPassword.value) {
    setupError.value = '请输入当前密码'
    return
  }
  setupLoading.value = true
  setupError.value = null
  try {
    const res = await unwrap(
      api.POST('/auth/totp/setup', {
        body: { password: setupPassword.value },
      }),
    )
    setupData.value = res
    const { default: QRCode } = await import('qrcode')
    qrDataUrl.value = await QRCode.toDataURL(res.otpauth_url, {
      width: 192,
      margin: 2,
      color: { dark: '#0f172a', light: '#ffffff' },
    })
    setupStep.value = 'verify'
  } catch (err) {
    setupError.value = err
  } finally {
    setupLoading.value = false
  }
}

async function enableTotp() {
  const code = verifyCode.value.trim()
  if (!/^\d{6}$/.test(code)) {
    setupError.value = '请输入 6 位数字验证码'
    return
  }
  setupLoading.value = true
  setupError.value = null
  try {
    const res = await unwrap(
      api.POST('/auth/totp/enable', {
        body: { code },
      }),
    )
    recoveryCodes.value = res.codes
    setupStep.value = 'recovery'
    await session.load(true)
    message.success('两步验证已开启')
  } catch (err) {
    setupError.value = err
    if (isApiError(err) && err.code === 'totp_setup_required') {
      setupStep.value = 'password'
      setupData.value = null
      qrDataUrl.value = ''
    }
  } finally {
    setupLoading.value = false
  }
}

// ---------- 关闭两步验证 ----------
const disableModalOpen = ref(false)
const disableLoading = ref(false)
const disableError = ref<unknown>(null)
const disableForm = reactive({
  password: '',
  code: '',
})

function openDisableModal() {
  disableForm.password = ''
  disableForm.code = ''
  disableError.value = null
  disableModalOpen.value = true
}

async function handleDisableTotp() {
  if (!disableForm.password || !disableForm.code.trim()) {
    disableError.value = '请填写当前密码以及 6 位验证码或恢复码'
    return
  }
  disableLoading.value = true
  disableError.value = null
  try {
    await unwrap(
      api.POST('/auth/totp/disable', {
        body: {
          password: disableForm.password,
          code: disableForm.code.trim(),
        },
      }),
    )
    disableModalOpen.value = false
    await session.load(true)
    message.success('两步验证已关闭')
  } catch (err) {
    disableError.value = err
  } finally {
    disableLoading.value = false
  }
}
</script>

<template>
  <NGrid cols="1 m:2" :x-gap="16" :y-gap="16" responsive="screen">
    <NGi>
      <NCard size="small" class="security-card">
        <template #header>
          <div class="card-title-row">
            <NIcon :component="Lock" :size="18" aria-hidden="true" />
            <span>修改管理员密码</span>
          </div>
        </template>

        <p class="card-hint">修改密码后，除当前会话外的其他登录会话将全部失效。</p>
        <ErrorAlert :error="pwdError" />

        <NForm
          ref="pwdFormRef"
          :model="pwdForm"
          :rules="pwdRules"
          label-placement="top"
          @submit.prevent="handleChangePassword"
        >
          <NFormItem
            label="当前密码"
            path="current_password"
            :label-props="{ for: 'pwd-current' }"
            :validation-status="pwdFieldErrors.current_password ? 'error' : undefined"
            :feedback="pwdFieldErrors.current_password"
          >
            <NInput
              v-model:value="pwdForm.current_password"
              type="password"
              show-password-on="click"
              placeholder="输入当前使用的密码"
              :input-props="{ id: 'pwd-current', autocomplete: 'current-password' }"
              :disabled="pwdSaving"
            />
          </NFormItem>

          <NFormItem
            label="新密码"
            path="new_password"
            :label-props="{ for: 'pwd-new' }"
            :validation-status="pwdFieldErrors.new_password ? 'error' : undefined"
            :feedback="pwdFieldErrors.new_password"
          >
            <NInput
              v-model:value="pwdForm.new_password"
              type="password"
              show-password-on="click"
              :placeholder="adminPasswordPlaceholder"
              :input-props="{ id: 'pwd-new', autocomplete: 'new-password' }"
              :disabled="pwdSaving"
            />
          </NFormItem>

          <NFormItem
            label="确认新密码"
            path="confirm_password"
            :label-props="{ for: 'pwd-confirm' }"
          >
            <NInput
              v-model:value="pwdForm.confirm_password"
              type="password"
              show-password-on="click"
              placeholder="再次输入新密码"
              :input-props="{ id: 'pwd-confirm', autocomplete: 'new-password' }"
              :disabled="pwdSaving"
            />
          </NFormItem>

          <NButton type="primary" attr-type="submit" :loading="pwdSaving">更新密码</NButton>
        </NForm>
      </NCard>
    </NGi>

    <NGi>
      <NCard size="small" class="security-card">
        <template #header>
          <div class="card-title-row">
            <NIcon :component="KeyRound" :size="18" aria-hidden="true" />
            <span>两步验证（TOTP）</span>
          </div>
        </template>
        <template #header-extra>
          <StatusBadge
            :type="totpEnabled ? 'success' : 'default'"
            :label="totpEnabled ? '已开启' : '未开启'"
            :icon="totpEnabled ? ShieldCheck : ShieldAlert"
          />
        </template>

        <p class="card-hint">
          开启后登录需额外提供身份验证器（如 Google Authenticator、1Password 等）生成的 6 位动态验证码。
        </p>

        <NAlert v-if="!totpEnabled" type="info" class="totp-note">
          启用时将生成一次性恢复码，用于在丢失验证器设备时登录面板。
        </NAlert>

        <div class="totp-actions">
          <NButton v-if="!totpEnabled" type="primary" @click="openEnableModal">
            开启两步验证
          </NButton>
          <NButton v-else type="error" secondary @click="openDisableModal">
            关闭两步验证
          </NButton>
        </div>
      </NCard>
    </NGi>
  </NGrid>

  <!-- 开启 TOTP 弹窗 -->
  <NModal
    v-model:show="setupModalOpen"
    preset="card"
    :title="
      setupStep === 'password'
        ? '验证管理员密码'
        : setupStep === 'verify'
          ? '绑定身份验证器'
          : '保存一次性恢复码'
    "
    :aria-label="
      setupStep === 'password'
        ? '验证管理员密码'
        : setupStep === 'verify'
          ? '绑定身份验证器'
          : '保存一次性恢复码'
    "
    :closable="setupStep !== 'recovery' && !setupLoading"
    :mask-closable="setupStep !== 'recovery' && !setupLoading"
    :close-on-esc="setupStep !== 'recovery' && !setupLoading"
    style="width: min(460px, calc(100vw - 24px))"
  >
    <ErrorAlert :error="setupError" />

    <div v-if="setupStep === 'password'" class="modal-stack">
      <p class="card-hint">生成两步验证密钥前，请先确认当前管理员密码。</p>
      <NFormItem label="当前密码" :label-props="{ for: 'totp-setup-password' }" :show-feedback="false">
        <NInput
          v-model:value="setupPassword"
          type="password"
          show-password-on="click"
          placeholder="输入当前密码"
          :input-props="{ id: 'totp-setup-password', autocomplete: 'current-password' }"
          :disabled="setupLoading"
          @keydown.enter="requestTotpSecret"
        />
      </NFormItem>
    </div>

    <div v-else-if="setupStep === 'verify' && setupData" class="modal-stack">
      <p class="card-hint">使用身份验证器扫描下方二维码（本地生成），或手动输入密钥：</p>
      <div class="qr-box">
        <img v-if="qrDataUrl" :src="qrDataUrl" alt="两步验证二维码" width="192" height="192" />
      </div>
      <div class="secret-box">
        <code class="mono secret-code">{{ setupData.secret }}</code>
        <CopyButton :text="setupData.secret" label="复制密钥" />
      </div>
      <NFormItem
        label="输入验证器生成的 6 位验证码"
        :label-props="{ for: 'totp-verify-code' }"
        :show-feedback="false"
      >
        <NInput
          v-model:value="verifyCode"
          placeholder="000000"
          maxlength="6"
          class="mono"
          :input-props="{ id: 'totp-verify-code', autocomplete: 'one-time-code' }"
          :disabled="setupLoading"
          @keydown.enter="enableTotp"
        />
      </NFormItem>
    </div>

    <div v-else-if="setupStep === 'recovery'" class="modal-stack">
      <NAlert type="warning" title="请立即保存恢复码">
        以下一次性恢复码仅在此时显示一次。当无法获取 6 位验证码时，可使用其中任意一条登录（每条限用一次）。
      </NAlert>
      <div class="recovery-grid mono">
        <span v-for="code in recoveryCodes" :key="code" class="recovery-item">{{ code }}</span>
      </div>
      <CopyButton :text="recoveryCodesText" label="复制全部恢复码" block />
    </div>

    <template #footer>
      <NSpace justify="end">
        <NButton
          v-if="setupStep !== 'recovery'"
          :disabled="setupLoading"
          @click="setupModalOpen = false"
        >
          取消
        </NButton>
        <NButton
          v-if="setupStep === 'password'"
          type="primary"
          :loading="setupLoading"
          @click="requestTotpSecret"
        >
          下一步
        </NButton>
        <NButton
          v-else-if="setupStep === 'verify'"
          type="primary"
          :loading="setupLoading"
          @click="enableTotp"
        >
          确认开启
        </NButton>
        <NButton v-else type="primary" @click="setupModalOpen = false">
          我已妥善保存
        </NButton>
      </NSpace>
    </template>
  </NModal>

  <!-- 关闭 TOTP 弹窗 -->
  <NModal
    v-model:show="disableModalOpen"
    preset="card"
    title="关闭两步验证"
    aria-label="关闭两步验证"
    :closable="!disableLoading"
    :mask-closable="!disableLoading"
    :close-on-esc="!disableLoading"
    style="width: min(440px, calc(100vw - 24px))"
  >
    <ErrorAlert :error="disableError" />
    <NForm label-placement="top" @submit.prevent="handleDisableTotp">
      <NFormItem label="当前密码" :label-props="{ for: 'totp-disable-password' }">
        <NInput
          v-model:value="disableForm.password"
          type="password"
          show-password-on="click"
          placeholder="输入当前密码"
          :input-props="{ id: 'totp-disable-password', autocomplete: 'current-password' }"
          :disabled="disableLoading"
        />
      </NFormItem>
      <NFormItem label="6 位验证码或恢复码" :label-props="{ for: 'totp-disable-code' }">
        <NInput
          v-model:value="disableForm.code"
          placeholder="输入验证码或恢复码"
          class="mono"
          :input-props="{ id: 'totp-disable-code', autocomplete: 'one-time-code' }"
          :disabled="disableLoading"
          @keydown.enter="handleDisableTotp"
        />
      </NFormItem>
    </NForm>
    <template #footer>
      <NSpace justify="end">
        <NButton :disabled="disableLoading" @click="disableModalOpen = false">取消</NButton>
        <NButton type="error" :loading="disableLoading" @click="handleDisableTotp">
          确认关闭
        </NButton>
      </NSpace>
    </template>
  </NModal>
</template>

<style scoped>
.security-card {
  height: 100%;
}

.card-title-row {
  display: inline-flex;
  align-items: center;
  gap: 8px;
}

.card-hint {
  margin: 0 0 12px;
  font-size: 13px;
  line-height: 1.5;
  color: var(--zfrp-text-muted);
}

.totp-note {
  margin-bottom: 14px;
}

.totp-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.modal-stack {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.qr-box {
  display: flex;
  justify-content: center;
  padding: 12px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: #ffffff;
}

.secret-box {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 8px 10px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
}

.secret-code {
  font-size: 13px;
  overflow-wrap: anywhere;
}

.recovery-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 8px;
  padding: 12px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
}

.recovery-item {
  font-size: 13px;
  text-align: center;
}
</style>
