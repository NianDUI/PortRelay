// Run from the project root with playwright-core and Chrome.
const {chromium}=require('playwright-core'),fs=require('fs'),assert=require('assert')
const read=name=>fs.readFileSync('web/'+name,'utf8')
const html=read('index.html').replace('<!--LIVE-->',()=>read('live.html')).replace('/*LIVE_JS*/',()=>read('live.js')).replace('/*LIVE_CSS*/',()=>read('live.css'))
;(async()=>{
 const browser=await chromium.launch({channel:'chrome',headless:true})
 try{
  const code='PR1.test_token',qr='iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII='
  for(const mobile of [false,true]){
   const p=await browser.newPage({viewport:{width:mobile?390:1100,height:820}})
   p.setDefaultTimeout(5000)
   const errors=[],actions=[]
   p.on('pageerror',e=>errors.push(e.message))
   const url='http://portrelay.test/?'+(mobile?'android':'app')
   const device=mobile?{Name:'Phone'}:{Enabled:true,Owner:true,Name:'PC',Devices:[{ID:'old',Pending:true,Until:1,Name:'Old'}]}
   await p.route('**/*',r=>{
    const req=r.request()
    if(req.url()===url)return r.fulfill({contentType:'text/html',body:html})
    if(!req.url().endsWith('/api/sync'))return r.abort()
    if(req.method()==='GET')return r.fulfill({json:device})
    const x=req.postDataJSON()
    actions.push(x)
    return r.fulfill({json:x.Action==='invite'?{qr,code}:{}})
   })
   await p.goto(url+'#devices')
   const draw=()=>p.evaluate(d=>{state={config:{relays:[]}};drawDevices(d)},device)
   await draw()
   if(!mobile){
    await p.click('[data-sync=invite]')
    await p.waitForFunction(()=>!syncWorking&&$('inviteQR').naturalWidth>0)
    assert(await p.isVisible('#inviteQR'))
    assert.equal(await p.inputValue('#inviteText'),code)
    assert.match(await p.innerText('#inviteTime'),/^(5:00|4:5\d)$/)
    device.Devices.push({ID:'new',Pending:true,Until:2,Name:'New'})
    await draw()
    assert(!await p.isVisible('#inviteQR'))
    assert.equal(await p.inputValue('#inviteText'),'')
    assert(await p.isVisible('[data-sync=approve][data-id=new]'))
   }else{
    assert(await p.isVisible('#scanPair'))
    await p.evaluate(c=>receivePairCode(c),code)
    assert.equal(await p.inputValue('#pairToken'),code)
    assert(!actions.some(x=>x.Action==='join'))
    await p.click('[data-sync=join]')
    await p.waitForFunction(()=>!syncWorking&&!$('pairToken').value)
    const join=actions.find(x=>x.Action==='join')
    assert.equal(join.Code,code)
    assert.equal(join.Direction,'download')
   }
   assert.deepEqual(errors,[])
   await p.close()
  }
  console.log('Pairing checks passed')
 }finally{await browser.close()}
})().catch(e=>{console.error(e);process.exitCode=1})
