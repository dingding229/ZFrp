import type { Schemas } from '@/api/client'
import type { AlertChannelType } from './alertMeta'

export type AlertChannelWithError = Schemas['AlertChannel'] & {
  last_error?: string | null
  last_error_at?: string | null
}

export interface AlertChannelFormState {
  name: string
  type: AlertChannelType
  enabled: boolean
  tgChatId: string
  tgBotToken: string
  emailHost: string
  emailPort: number | null
  emailSecurity: 'starttls' | 'tls' | 'none'
  emailUsername: string
  emailPassword: string
  emailClearPassword: boolean
  emailFrom: string
  emailTo: string[]
  webhookUrl: string
  webhookSecret: string
  webhookClearSecret: boolean
}

export function isEmailConnChanged(
  form: AlertChannelFormState,
  editingChannel: AlertChannelWithError | null,
): boolean {
  const orig = editingChannel?.email
  if (!editingChannel || !orig) return false
  return (
    form.emailHost.trim() !== orig.host ||
    form.emailPort !== orig.port ||
    form.emailSecurity !== orig.security ||
    form.emailUsername.trim() !== (orig.username ?? '')
  )
}

export function isWebhookUrlChanged(
  form: AlertChannelFormState,
  editingChannel: AlertChannelWithError | null,
): boolean {
  return editingChannel !== null && form.webhookUrl.trim().length > 0
}

/**
 * 构造通知渠道创建 / 更新请求体。
 *
 * 规则：
 * - 密钥（bot_token / password / signing_secret）仅写不读；
 * - 编辑 SMTP 或 Webhook 时若修改连接参数或地址：
 *   - 原有密钥：必须重新输入或显式勾选清除（空字符串）；
 *   - 原无密钥且输入框留空：必须显式提交空字符串 ""，以满足后端 422 校验；
 * - Telegram 的 bot_token 为必填，编辑时不支持清空。
 */
export function buildAlertChannelPayload(
  form: AlertChannelFormState,
  editingChannel: AlertChannelWithError | null,
): { payload?: Record<string, unknown>; errorMessage?: string } {
  const isEdit = editingChannel !== null
  const name = form.name.trim()
  if (!name) {
    return { errorMessage: '请输入渠道名称' }
  }

  const base: Record<string, unknown> = {
    name,
    enabled: form.enabled,
  }
  if (!isEdit) {
    base.type = form.type
  }

  if (form.type === 'telegram') {
    const chatId = form.tgChatId.trim()
    if (!chatId) {
      return { errorMessage: '请输入 Telegram Chat ID' }
    }
    const tg: Record<string, unknown> = { chat_id: chatId }
    if (!isEdit) {
      if (!form.tgBotToken.trim()) {
        return { errorMessage: '新建 Telegram 渠道时必须填写 Bot Token' }
      }
      tg.bot_token = form.tgBotToken.trim()
    } else if (form.tgBotToken.trim()) {
      tg.bot_token = form.tgBotToken.trim()
    }
    base.telegram = tg
    return { payload: base }
  }

  if (form.type === 'email') {
    const host = form.emailHost.trim()
    const from = form.emailFrom.trim()
    const to = form.emailTo.map((s) => s.trim()).filter(Boolean)
    const port = form.emailPort
    if (port === null || !Number.isInteger(port) || port < 1 || port > 65535) {
      return { errorMessage: 'SMTP 端口必须为 1–65535 之间的整数' }
    }
    if (!host || !from || to.length === 0) {
      return { errorMessage: '请填写完整的 SMTP 主机、发件人地址和至少一个收件人邮箱' }
    }
    const email: Record<string, unknown> = {
      host,
      port,
      security: form.emailSecurity,
      from,
      to,
    }
    if (form.emailUsername.trim() || isEdit) {
      email.username = form.emailUsername.trim()
    }

    const connChanged = isEmailConnChanged(form, editingChannel)
    const hadPassword = Boolean(editingChannel?.email?.has_password)
    if (connChanged && hadPassword && !form.emailClearPassword && !form.emailPassword) {
      return {
        errorMessage:
          '已修改邮件主机、端口、加密方式或用户名，出于安全考虑必须重新输入 SMTP 密码或勾选清除已保存的密码',
      }
    }

    if (isEdit && form.emailClearPassword) {
      email.password = ''
    } else if (form.emailPassword) {
      email.password = form.emailPassword
    } else if (isEdit && connChanged && !hadPassword) {
      email.password = ''
    }

    base.email = email
    return { payload: base }
  }

  // Webhook
  const webhook: Record<string, unknown> = {}
  if (!isEdit) {
    if (!form.webhookUrl.trim()) {
      return { errorMessage: '新建 Webhook 渠道时必须填写回调 URL' }
    }
    webhook.url = form.webhookUrl.trim()
  } else if (form.webhookUrl.trim()) {
    webhook.url = form.webhookUrl.trim()
  }

  const urlChanged = isWebhookUrlChanged(form, editingChannel)
  const hadSecret = Boolean(editingChannel?.webhook?.has_signing_secret)
  if (urlChanged && hadSecret && !form.webhookClearSecret && !form.webhookSecret.trim()) {
    return {
      errorMessage:
        '已修改 Webhook 地址，出于安全考虑必须重新输入签名密钥或勾选清除签名密钥',
    }
  }

  if (isEdit && form.webhookClearSecret) {
    webhook.signing_secret = ''
  } else if (form.webhookSecret.trim()) {
    webhook.signing_secret = form.webhookSecret.trim()
  } else if (isEdit && urlChanged && !hadSecret) {
    webhook.signing_secret = ''
  }

  base.webhook = webhook
  return { payload: base }
}
