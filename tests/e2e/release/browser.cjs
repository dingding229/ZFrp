const { chromium } = require('@playwright/test');
const fs = require('fs');
(async () => {
  const browser = await chromium.launch({headless:true, args:['--no-sandbox','--disable-dev-shm-usage']});
  const context = await browser.newContext({ignoreHTTPSErrors:true});
  const page = await context.newPage();
  await page.goto('https://panel.t3.invalid/', {waitUntil:'domcontentloaded', timeout:30000});
  const password = fs.readFileSync('/release/password','utf8');
  const result = await page.evaluate(async (password) => {
    const response = await fetch('/api/v1/auth/login', {method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({username:'release-admin',password})});
    return response.status;
  }, password);
  if (result !== 200) throw Error('login status '+result);
  const cookies = await context.cookies();
  if (!cookies.some(c => c.secure && c.httpOnly)) throw Error('secure HttpOnly session cookie missing');
  const source = await page.evaluate(async () => (await (await fetch('/api/v1/auth/sessions')).json()).items.find(s=>s.current).ip);
  if (source !== process.env.T3_EXPECT_IP) throw Error('session source IP mismatch');
  await page.evaluate(() => new Promise((resolve,reject) => {
    const timer = setTimeout(() => reject(Error('websocket timeout')),15000);
    const ws = new WebSocket('wss://panel.t3.invalid/api/v1/ws');
    ws.onmessage = e => { const m=JSON.parse(e.data); if(m.type==='ready'){ clearTimeout(timer); ws.close(); resolve(); } };
    ws.onerror = () => {clearTimeout(timer); reject(Error('websocket failed'));};
  }));
  console.log('PASS: browser login Secure cookie, real source IP and WebSocket');
  if (process.env.T3_PROXY === 'nginx') {
    const results = await page.evaluate(async () => Promise.all(Array.from({length:180}, async () => {
      try {return (await fetch('/api/v1/agent/enroll', {method:'POST',headers:{'Content-Type':'application/json'},body:'{}'})).status;} catch {return 0;}
    })));
    if (!results.includes(429)) throw Error('nginx rate limit did not return 429');
    console.log('PASS: nginx enrollment rate limiting returned 429');
  }
  await browser.close();
})().catch(e => {console.error(e.message); process.exit(1)});
