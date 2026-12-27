// Real panel and agents: an actual broken binary rolls back, then the frps
// device is paused across a whole hourly bucket. No API responses are mocked.
import { expect } from '@playwright/test'
import { readFile, writeFile } from 'node:fs/promises'

const hour = 3600000
const base = process.env.E2E_BASE_URL
const path = p => new URL(p, base).href
const tick = ms => new Promise(resolve => setTimeout(resolve, ms))
const label = ms => new Date(ms).toISOString().slice(0, 16).replace('T', ' ')

export async function g3Flow(page, context, get) {
  async function action(name) {
    await writeFile(`/work/${name}.request`, '1')
    await expect.poll(async () => { try { return await readFile(`/work/${name}.ack`, 'utf8') } catch { return '' } }, {timeout:120000}).toContain('ok')
  }
  async function send(method, endpoint, data, expected) {
    const r = await page.evaluate(async ({method,endpoint,data}) => {
      const res = await fetch('/api/v1'+endpoint, {method, headers:{'Content-Type':'application/json'},body:JSON.stringify(data)})
      return {status:res.status, body:await res.json()}
    }, {method,endpoint,data})
    expect(r.status, `${method} ${endpoint}`).toBe(expected)
    return r.body
  }
  const client = (await get('/frpc?page=1&page_size=100')).items.find(x => x.name === 'ui-frpc-connection')
  expect(client?.id).toBeTruthy()
  const initial = await get(`/instances/${client.id}`)
  const oldVersion = initial.version
  expect(oldVersion).toBeTruthy()
  await action('g3-seed')
  await send('PATCH','/settings',{frp_download_mirror:'http://target:9003/fixture'},200)
  const job = await send('POST','/upgrades',{version:'0.72.2-g3fixture',instance_ids:[client.id],allow_untested:true},202)
  let details
  await expect.poll(async () => {
    details = await get(`/upgrades/${job.id}`)
    return details?.items?.[0]?.status
  }, {timeout:180000,intervals:[1000]}).toBe('rolled_back')
  const item = details.items[0]
  expect(item.from_version).toBe(oldVersion)
  expect(item.error_message || item.error_code).toBeTruthy()
  await expect.poll(async () => {
    const state = await get(`/instances/${client.id}`)
    return state?.state === 'running' && state?.version === oldVersion
  }, {timeout:120000}).toBe(true)
  const remote = await context.newPage()
  try {
    await expect.poll(async () => {
      try { const r=await remote.goto('http://ui.t1.invalid:18080/',{timeout:4000}); return r?.status()===200 && (await remote.textContent('body'))==='http:e2e-payload' } catch { return false }
    },{timeout:120000,intervals:[2000]}).toBe(true)
  } finally { await remote.close() }
  for (const width of [1440,360]) {
    await page.setViewportSize({width,height:900})
    await page.goto(path('/releases?tab=jobs'))
    const card=page.locator('.job-card').filter({hasText:job.id})
    await expect(card).toBeVisible({timeout:30000})
    await expect(card.getByText(`已自动回退至 ${oldVersion}：`)).toBeVisible()
    await expect(card.getByText(item.error_message || item.error_code,{exact:false})).toBeVisible()
    expect(await page.evaluate(()=>document.documentElement.scrollWidth-document.documentElement.clientWidth)).toBeLessThanOrEqual(1)
    console.log(`G3_UPGRADE width=${width} real_job=rolled_back old_version=${oldVersion} actual_tunnel=ok`)
  }
  const idle = await send('POST','/tunnels',{frpc_id:client.id,name:'g3-idle-tcp',type:'tcp',local_ip:'127.0.0.1',local_port:9001,remote_port:12019},201)
  const from = new Date(Math.floor(Date.now()/hour)*hour).toISOString()
  const to = new Date(Date.parse(from)+hour).toISOString()
  const series = (a,b) => `/stats/traffic?granularity=hour&from=${encodeURIComponent(new Date(a).toISOString())}&to=${encodeURIComponent(new Date(b).toISOString())}&tunnel_id=${encodeURIComponent(idle.id)}`
  let zero
  await expect.poll(async () => {
    const stats = await get(series(from,to))
    zero = stats?.points?.find(p=>p.bytes_in===0 && p.bytes_out===0)
    return Boolean(zero)
  }, {timeout:180000,intervals:[2000]}).toBe(true)
  const zeroHour = Math.floor(Date.parse(zero.at)/hour)*hour
  await action('g3-pause-server')
  const gapHour = Math.floor(Date.now()/hour)*hour + hour
  const resumeAt = gapHour + hour + 45000
  console.log(`G3_GAP paused_at=${new Date().toISOString()} zero_hour=${new Date(zeroHour).toISOString()} missing_hour=${new Date(gapHour).toISOString()} resume_at=${new Date(resumeAt).toISOString()}`)
  try {
    await expect.poll(async () => (await get('/nodes?page=1&page_size=100')).items.find(x=>x.name==='ui-frps')?.online,{timeout:120000,intervals:[3000]}).toBe(false)
    await tick(Math.max(0,resumeAt-Date.now()))
  } finally { await action('g3-resume-server') }
  await expect.poll(async () => (await get('/nodes?page=1&page_size=100')).items.find(x=>x.name==='ui-frps')?.online,{timeout:180000,intervals:[3000]}).toBe(true)
  const stats=await get(series(zeroHour,gapHour+hour))
  expect(stats.granularity).toBe('hour')
  expect(stats.points.some(p=>Math.floor(Date.parse(p.at)/hour)*hour===zeroHour && p.bytes_in===0 && p.bytes_out===0)).toBe(true)
  expect(stats.points.some(p=>Math.floor(Date.parse(p.at)/hour)*hour===gapHour)).toBe(false)
  for (const width of [1440,360]) {
    await page.setViewportSize({width,height:900})
    await page.goto(path('/stats'))
    await page.getByLabel('统计维度').click()
    await page.locator('.n-base-select-option').filter({hasText:'按隧道'}).first().click()
    await page.getByLabel('选择具体对象').click()
    await page.locator('.n-base-select-option').filter({hasText:'g3-idle-tcp'}).first().click()
    await expect(page.getByRole('img',{name:/入站与出站流量趋势/})).toBeVisible({timeout:45000})
    await page.getByRole('button',{name:'查看数据明细'}).click()
    const zeroRow = page.locator(width===360?'.bucket-card':'.n-data-table-tr').filter({hasText:label(zeroHour)}).first()
    const gapRow = page.locator(width===360?'.bucket-card':'.n-data-table-tr').filter({hasText:label(gapHour)}).first()
    await expect(zeroRow).toContainText('0 B')
    await expect(zeroRow).not.toContainText('无数据')
    await expect(gapRow).toContainText(width===360?'无采样数据':'无数据（断开）')
    expect(await page.evaluate(()=>document.documentElement.scrollWidth-document.documentElement.clientWidth)).toBeLessThanOrEqual(1)
    console.log(`G3_GAP width=${width} true_zero=0B offline_hour=missing`)
  }
}
