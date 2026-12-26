const { chromium } = require('@playwright/test');
const fs=require('fs');
(async () => {
  const password=fs.readFileSync('/release/password','utf8');
  const target=fs.readFileSync('/release/name','utf8');
  const browser=await chromium.launch({headless:true,args:['--no-sandbox','--disable-dev-shm-usage']});
  const context=await browser.newContext();
  await context.addInitScript(()=>{window.__t3x=0});
  const page=await context.newPage();
  let dialogs=0;page.on('dialog',async d=>{dialogs++;await d.dismiss()});
  await page.goto('http://panel:8080/',{waitUntil:'domcontentloaded'});
  let status=await page.evaluate(async password=>(await fetch('/api/v1/auth/login',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({username:'release-admin',password})})).status,password);
  if(status!==200)throw Error('login failed '+status);
  await page.goto('http://panel:8080/devices',{waitUntil:'domcontentloaded'});
  await page.getByText(target,{exact:true}).first().waitFor({timeout:45000});
  const result=await page.evaluate(()=>({executed:!!window.__t3x, count:document.querySelectorAll('img[onerror]').length}));
  if(result.executed||result.count||dialogs){console.error('HIGH: executable content encountered');process.exit(42)}
  const instance=fs.readFileSync('/release/instance','utf8');
  await page.goto('http://panel:8080/logs?instance_id='+encodeURIComponent(instance),{waitUntil:'domcontentloaded'});
  const line=page.locator('.log-text').filter({hasText:'t3-log-fixture <b>text</b>'}).first();
  await line.waitFor({timeout:45000});
  if(await line.locator('b').count())throw Error('log text interpreted as HTML');
  if(await page.evaluate(()=>!!window.__t3x)||dialogs){console.error('HIGH: executable content encountered');process.exit(42)}
  console.log('PASS browser name and log text rendering; no script execution');
  await browser.close();
})().catch(e=>{console.error('browser regression failed:',e.message);process.exit(1)});
