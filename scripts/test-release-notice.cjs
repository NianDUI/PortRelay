// Run from the project root with playwright-core and Chrome. All requests are intercepted.
const {chromium}=require('playwright-core'),fs=require('fs'),assert=require('assert')
const read=name=>fs.readFileSync('web/'+name,'utf8')
const html=read('index.html').replace('<!--LIVE-->',()=>read('live.html')).replace('/*LIVE_JS*/',()=>read('live.js')).replace('/*LIVE_CSS*/',()=>read('live.css'))
;(async()=>{
 const browser=await chromium.launch({channel:'chrome',headless:true})
 try{
 for(const mobile of [false,true]){
  const p=await browser.newPage({viewport:{width:mobile?390:1060,height:820}})
  p.setDefaultTimeout(6500)
  if(mobile)await p.addInitScript(()=>Object.defineProperty(window,'localStorage',{get(){throw Error('disabled')}}))
  const errors=[],actions=[]
  p.on('pageerror',e=>errors.push(e.message))
  const url='http://portrelay.test/?'+(mobile?'android':'app')
  const device={Enabled:true,Pending:false}
  const info={local:'1.0',core:'1.0',rules:1,nodes:'',available:'yes',status:'可更新到 1.1 · 1 MB',newCore:'1.1'}
  await p.route('**/*',r=>{
   const req=r.request()
   if(req.url()===url)return r.fulfill({contentType:'text/html',body:html})
   if(!req.url().endsWith('/api/sync'))return r.abort()
   if(req.method()==='GET')return r.fulfill({json:device})
   const action=req.postDataJSON().Action
   actions.push(action)
   return r.fulfill({json:action==='checkUpdate'?info:{}})
  })
  await p.goto(url)
  const dialog=p.locator('#releaseNotice')
  await dialog.waitFor()
  assert(await dialog.evaluate(el=>el.scrollWidth<=el.clientWidth))
  await p.click('#skipVersion')
  await p.reload()
  await p.waitForFunction(()=>!webChecking&&webChecked>0)
  const run=()=>p.evaluate(async()=>{clearTimeout(releaseTimer);await autoRelease()})
  await run()
  assert.equal(actions.filter(a=>a==='checkUpdate').length,2)
  assert(!await dialog.isVisible())
  await p.evaluate(()=>checkRelease(false))
  assert(await p.evaluate(()=>!$('getRelease').hidden))
  delete info.available
  info.status='已是最新版本'
  delete info.newCore
  await run()
  assert(!await dialog.isVisible())
  info.newCore='1.2'
  device.Pending=true
  await run()
  device.Pending=false
  await p.evaluate(()=>window.setRelayVisible(false))
  await run()
  assert.equal(actions.filter(a=>a==='checkUpdate').length,4)
  await p.evaluate(()=>{window.setRelayVisible(true);dirty=true})
  await run()
  assert(!await dialog.isVisible())
  await p.evaluate(()=>{dirty=false})
  await run()
  assert.match(await dialog.innerText(),/1\.2/)
  await p.click('#reviewVersion')
  assert(await p.locator('#upgradeCore').isVisible())
  assert(actions.every(a=>['checkUpdate','webUpdate'].includes(a)))
  assert.deepEqual(errors,[])
  await p.close()
 }
 console.log('Release notice checks passed')
 }finally{await browser.close()}
})().catch(e=>{console.error(e);process.exitCode=1})
