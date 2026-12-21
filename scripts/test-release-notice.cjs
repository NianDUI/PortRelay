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
  const info={local:(mobile?'android':'darwin')+'-arm64 1.0.0',core:'1.0.0',rules:1,nodes:'',available:'yes',status:'可更新到 1.1.0 · 1 MB'}
  await p.route('**/*',r=>{
   const req=r.request()
   if(req.url()===url)return r.fulfill({contentType:'text/html',body:html})
   if(!req.url().endsWith('/api/sync'))return r.abort()
   if(req.method()==='GET')return r.fulfill({json:device})
   const action=req.postDataJSON().Action
   actions.push(action)
   if(action==='autoCore')device.AutoCore=req.postDataJSON().Allow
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
  assert(!await dialog.isVisible(),'core-only updates must not interrupt')
  Object.assign(info,{available:'yes',local:'darwin-arm64 1.2.10',core:'1.2.12',status:'可更新到 1.2.12 · 11.3 MB'})
  delete info.newCore
  await run()
  assert(!await dialog.isVisible(),'running 1.2.12 core on older shell')
  info.local='windows-amd64 1.2.9'
  info.core='1.2.10'
  info.newCore='1.2.12'
  await run()
  assert(!await dialog.isVisible(),'hot update available')
  await p.evaluate(()=>checkRelease(false))
  assert(await p.evaluate(()=>!$('upgradeCore').hidden&&$('releaseStatus').innerText.includes('可选')))
  info.installRequired='yes'
  await run()
  assert.match(await dialog.innerText(),/1\.2\.12/)
  await p.click('#reviewVersion')
  assert(await p.locator('#upgradeCore').isVisible())
  assert(actions.every(a=>['checkUpdate','webUpdate'].includes(a)))
  Object.assign(device,{SupportsAutoCore:!mobile,SupportsDeviceNames:true,AutoCore:false,AppVersion:'1.2.10',CoreVersion:'1.2.12',WebVersion:'0123456789',RulesVersion:3,Name:'test',Hub:'localhost'})
  await p.evaluate(d=>{state={config:{relays:[]}};drawDevices(d)},device)
  assert.equal(await p.locator('#syncHead .deviceVersions b').count(),4)
  assert.equal(await p.locator('#autoCoreToggle').isVisible(),!mobile)
  if(!mobile){
   await p.click('#autoCoreToggle')
   await p.waitForFunction(()=>$('autoCoreToggle').getAttribute('aria-checked')==='true')
   assert.equal(device.AutoCore,true)
  }
  const list=await p.evaluate(()=>releaseNodes('one · linux-amd64 1.2.13 · 已是最新\ntwo · 不可用\nslow · 不可用 · 版本查询超时',[{host:'one'},{host:'two'},{host:'third'},{host:'external',type:'tcp'}]))
  for(const label of ['中转节点版本 · 5','版本查询超时','已是最新','版本查询失败','未列入设备同步节点','外部 TCP'])assert(list.includes(label))
  assert.deepEqual(errors,[])
  await p.close()
 }
 console.log('Release notice checks passed')
 }finally{await browser.close()}
})().catch(e=>{console.error(e);process.exitCode=1})
