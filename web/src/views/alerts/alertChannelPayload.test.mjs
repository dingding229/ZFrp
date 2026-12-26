import test from 'node:test'
import assert from 'node:assert/strict'

const { buildAlertChannelPayload } = await import('./alertChannelPayload.ts')

function makeEmailChannel(overrides = {}) {
  return {
    id: 'ch_email_1',
    name: 'ops-email',
    type: 'email',
    enabled: true,
    email: {
      host: 'smtp.example.com',
      port: 587,
      security: 'starttls',
      username: 'mailer@example.com',
      has_password: false,
      from: 'noreply@example.com',
      to: ['ops@example.com'],
    },
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

function makeWebhookChannel(overrides = {}) {
  return {
    id: 'ch_wh_1',
    name: 'ops-hook',
    type: 'webhook',
    enabled: true,
    webhook: {
      url_masked: 'https://hooks.example.com/***',
      has_signing_secret: false,
    },
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

function makeEmailForm(overrides = {}) {
  return {
    name: 'ops-email',
    type: 'email',
    enabled: true,
    tgChatId: '',
    tgBotToken: '',
    emailHost: 'smtp.example.com',
    emailPort: 587,
    emailSecurity: 'starttls',
    emailUsername: 'mailer@example.com',
    emailPassword: '',
    emailClearPassword: false,
    emailFrom: 'noreply@example.com',
    emailTo: ['ops@example.com'],
    webhookUrl: '',
    webhookSecret: '',
    webhookClearSecret: false,
    ...overrides,
  }
}

function makeWebhookForm(overrides = {}) {
  return {
    name: 'ops-hook',
    type: 'webhook',
    enabled: true,
    tgChatId: '',
    tgBotToken: '',
    emailHost: '',
    emailPort: 587,
    emailSecurity: 'starttls',
    emailUsername: '',
    emailPassword: '',
    emailClearPassword: false,
    emailFrom: '',
    emailTo: [],
    webhookUrl: '',
    webhookSecret: '',
    webhookClearSecret: false,
    ...overrides,
  }
}

test('Webhook 编辑：无原密钥且修改 URL 留空时显式提交 signing_secret=""', () => {
  const ch = makeWebhookChannel()
  const res = buildAlertChannelPayload(
    makeWebhookForm({ webhookUrl: 'https://hooks.example.com/new' }),
    ch,
  )
  assert.equal(res.errorMessage, undefined)
  assert.deepEqual(res.payload?.webhook, {
    url: 'https://hooks.example.com/new',
    signing_secret: '',
  })
})

test('Webhook 编辑：原有密钥且修改 URL 时未重填且未清除应阻止提交', () => {
  const ch = makeWebhookChannel({
    webhook: { url_masked: 'https://hooks.example.com/***', has_signing_secret: true },
  })
  const blocked = buildAlertChannelPayload(
    makeWebhookForm({ webhookUrl: 'https://hooks.example.com/new' }),
    ch,
  )
  assert.ok(blocked.errorMessage?.includes('签名密钥'))

  const cleared = buildAlertChannelPayload(
    makeWebhookForm({ webhookUrl: 'https://hooks.example.com/new', webhookClearSecret: true }),
    ch,
  )
  assert.deepEqual(cleared.payload?.webhook, {
    url: 'https://hooks.example.com/new',
    signing_secret: '',
  })
})

test('Webhook 编辑：URL 未改且未填密钥时不传 url 与 signing_secret', () => {
  const ch = makeWebhookChannel({
    webhook: { url_masked: 'https://hooks.example.com/***', has_signing_secret: true },
  })
  const res = buildAlertChannelPayload(makeWebhookForm({ enabled: false }), ch)
  assert.equal(res.errorMessage, undefined)
  assert.deepEqual(res.payload?.webhook, {})
})

test('SMTP 编辑：无原密码且修改主机/端口/加密/用户名留空时显式提交 password=""', () => {
  const ch = makeEmailChannel()
  const res = buildAlertChannelPayload(
    makeEmailForm({ emailHost: 'smtp2.example.com' }),
    ch,
  )
  assert.equal(res.errorMessage, undefined)
  assert.equal(res.payload?.email?.password, '')

  const portChanged = buildAlertChannelPayload(
    makeEmailForm({ emailPort: 465, emailSecurity: 'tls' }),
    ch,
  )
  assert.equal(portChanged.payload?.email?.password, '')
})

test('SMTP 编辑：原有密码且修改连接参数时留空应提示，勾选清除时提交 password=""', () => {
  const ch = makeEmailChannel({
    email: {
      host: 'smtp.example.com',
      port: 587,
      security: 'starttls',
      username: 'mailer@example.com',
      has_password: true,
      from: 'noreply@example.com',
      to: ['ops@example.com'],
    },
  })
  const blocked = buildAlertChannelPayload(
    makeEmailForm({ emailUsername: 'other@example.com' }),
    ch,
  )
  assert.ok(blocked.errorMessage?.includes('密码'))

  const cleared = buildAlertChannelPayload(
    makeEmailForm({ emailUsername: 'other@example.com', emailClearPassword: true }),
    ch,
  )
  assert.equal(cleared.payload?.email?.password, '')
})

test('Telegram 编辑：留空保留原 token，填写新 token 则覆盖且无清空标记', () => {
  const tgChannel = {
    id: 'ch_tg_1',
    name: 'ops-tg',
    type: 'telegram',
    enabled: true,
    telegram: { chat_id: '-1001234', has_bot_token: true },
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  }
  const keep = buildAlertChannelPayload(
    {
      ...makeEmailForm(),
      name: 'ops-tg',
      type: 'telegram',
      tgChatId: '-1001234',
      tgBotToken: '',
    },
    tgChannel,
  )
  assert.deepEqual(keep.payload?.telegram, { chat_id: '-1001234' })

  const rotated = buildAlertChannelPayload(
    {
      ...makeEmailForm(),
      name: 'ops-tg',
      type: 'telegram',
      tgChatId: '-1001234',
      tgBotToken: '123456:NEW_TOKEN',
    },
    tgChannel,
  )
  assert.deepEqual(rotated.payload?.telegram, { chat_id: '-1001234', bot_token: '123456:NEW_TOKEN' })
})
