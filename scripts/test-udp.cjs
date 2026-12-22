// Run from the repository root with Go, Chrome and playwright-core.
// Two isolated processes use temporary identities and loopback ports only.
const assert=require('node:assert/strict')
const fs=require('node:fs'),os=require('node:os'),path=require('node:path')
const {execFileSync,spawn}=require('node:child_process')
const {once}=require('node:events')
const net=require('node:net'),dgram=require('node:dgram')
const {chromium}=require('playwright-core')
const host='127.0.0.1'
const selected=new Set()
async function bindBoth(tcp,udp){
 for(let i=0;i<16;i++){
  tcp.listen(0,host)
  await once(tcp,'listening')
  const n=tcp.address().port
  if(!selected.has(n)){
   try{
    udp.bind(n,host)
    await once(udp,'listening')
    selected.add(n)
    return n
   }catch(err){if(err.code!=='EADDRINUSE')throw err}
  }
  await new Promise(resolve=>tcp.close(resolve))
 }
 throw Error('No free TCP/UDP pair')
}
async function port(){
 const tcp=net.createServer(),udp=dgram.createSocket('udp4')
 const n=await bindBoth(tcp,udp)
 await Promise.all([new Promise(resolve=>tcp.close(resolve)),new Promise(resolve=>udp.close(resolve))])
 return n
}
async function main(){
 const dir=fs.mkdtempSync(path.join(os.tmpdir(),'relay-udp-'))
 const bin=path.join(dir,process.platform==='win32'?'relay.exe':'relay')
 const children=[]
 const tcp=net.createServer(c=>c.pipe(c)),udp=dgram.createSocket('udp4')
 let browser,client,sender
 function start(file,cfg){
  fs.writeFileSync(path.join(dir,file),JSON.stringify(cfg))
  const child=spawn(bin,[file],{cwd:dir,stdio:['ignore','ignore','inherit']})
  children.push(child)
  return child
 }
 try{
  execFileSync('go',['build','-o',bin,'./cmd/portrelay'])
  execFileSync(bin,['init'],{cwd:dir})
  fs.copyFileSync(path.join(dir,'keys','server.crt'),path.join(dir,'keys',host+'.crt'))
  const target=await bindBoth(tcp,udp)
  udp.on('message',(b,peer)=>udp.send(b,peer.port,peer.address))
  const backupTest=process.env.PORTRELAY_TEST_BACKUP==='1'
  const controlBackup=backupTest?await port():undefined
  const clientControl=backupTest?await port():undefined
  const control=await port(),data=await port(),local=await port(),web=await port()
  const addr=n=>host+':'+n
  const server=start('server.json',{mode:'server',host,control,controlBackup,ports:[data,data],quic:true,routes:[{name:'echo',target:addr(target),protocol:'both'}]})
  start('client.json',{mode:'client',web:addr(web),interface:'system',relays:[{host,control:clientControl||control,controlBackup,ports:[data,data]}],routes:[{name:'echo',listen:addr(local),policy:{direct:'relay'}}]})
  browser=await chromium.launch({channel:'chrome',headless:true,args:['--no-proxy-server']})
  const p=await browser.newPage({viewport:{width:1060,height:820}})
  p.setDefaultTimeout(10000)
  const errors=[]
  p.on('pageerror',e=>errors.push(e.message))
  await p.goto('http://'+addr(web)+'/?app')
  const setup=await p.evaluate(async host=>{
   const r=await fetch('/api/sync',{method:'POST',headers:{'X-PortRelay':'save','Content-Type':'application/json'},body:JSON.stringify({Action:'setup',Host:host})})
   return [r.status,await r.text()]
  },host)
  assert.equal(setup[0],200,setup[1])
  await p.click('nav button[data-view="devices"]')
  const syncBackups=p.locator('#syncOps [data-sync="refreshBackups"]')
  await syncBackups.click()
  await p.waitForFunction(()=>document.querySelector('#syncFeedback').textContent.includes('备用端口已同步'))
  if(!backupTest){
   const next=await port()
   for(const value of [next,0]){
    const version=await p.evaluate(async value=>{
     const state=await (await fetch('/api/state')).json()
     const sync=await (await fetch('/api/sync')).json()
     state.config.relays[0].controlBackup=value
     const r=await fetch('/api/config',{method:'POST',headers:{'X-Config-Version':state.versionTag,'X-PortRelay':'save','Content-Type':'application/json'},body:JSON.stringify(state.config)})
     if(!r.ok)throw Error(await r.text())
     return sync.Version
    },value)
    await p.waitForFunction(v=>syncInfo?.Version>v,version)
    if(value){
     p.once('dialog',d=>d.dismiss())
     await syncBackups.click()
     await p.waitForFunction(()=>document.querySelector('#syncFeedback').textContent.includes('已取消'))
     assert(!JSON.parse(fs.readFileSync(path.join(dir,'sync-local.json'))).Nodes[0].ControlBackup)
    }
    let message=''
    p.once('dialog',async d=>{message=d.message();await d.accept()})
    const applied=p.waitForResponse(r=>r.url().endsWith('/api/sync')&&r.request().postDataJSON()?.Action==='refreshBackups')
    await syncBackups.click()
    assert((await applied).ok())
    assert(message.includes(value?'未设置 → '+next:next+' → 未设置'))
    const nodes=JSON.parse(fs.readFileSync(path.join(dir,'sync-local.json'))).Nodes
    assert.equal(nodes.length,1)
    assert.equal(nodes[0].ControlBackup||0,value)
    await p.waitForFunction(()=>!syncWorking)
   }
  }
  await p.click('nav button[data-view="utilities"]')
  await p.click('#lanOpen')
  await p.waitForFunction(()=>document.querySelector('#lanKey').value.length===44)
  const probe=await p.evaluate(async()=>{
   const r=await fetch('/api/lan?preflight=1',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:'{}'})
   return [r.status,await r.text()]
  })
  assert([200,409].includes(probe[0]))
  if(probe[0]===200)assert.deepEqual(JSON.parse(probe[1]).checked,['10.91.1.1'])
  else assert(probe[1].includes('本机端口'))
  await p.check('#lanAutoDiscover')
  await p.waitForFunction(()=>$('lanMessage').textContent.includes('发现 0 台设备'))
  assert.deepEqual(await p.evaluate(()=>{
   const c={IP:'10.91.1.5',PublicKey:'example'}
   lanRow(true,c)
   const result=[localStorage.getItem('lan.autoDiscover'),lanCardState(c),lanCardState({...c,IP:'10.91.1.6'}),lanCardState({...c,PublicKey:'changed'})]
   $('lanPeers').lastElementChild.remove()
   return result
  }),['1','已添加','公钥已存在，请核对地址','地址冲突，请核对公钥'])
  await p.uncheck('#lanAutoDiscover')
  // Exercise native-shell visibility only. Never launch a system helper.
  assert.deepEqual(await p.evaluate(()=>{
   const states=[]
   for(const [platform,ready,active,helper] of [
    ['darwin',false,false,true],['darwin',true,false,true],
    ['darwin',true,true,true],['darwin',true,false,false],['windows',true,false,true],['windows',true,true,true],['',false,false,false]
   ]){
    drawLANStatus({systemPID:1212,systemHelper:helper,systemPlatform:platform,active:true,allowed:1,systemReady:ready,systemActive:active})
    if(platform==='windows'&&!active&&!document.getElementById('lanDesktopConnect').textContent.endsWith('PortRelayLAN.exe" 1212'))throw Error('Windows helper command')
    states.push(['lanDesktop','lanDesktopConnect','lanDesktopDisconnect'].map(id=>!!document.getElementById(id).getClientRects().length))
   }
   return states
  }),[[true,false,false],[true,true,false],[true,false,true],[true,false,false],[true,true,false],[true,false,true],[false,false,false]])
  assert.deepEqual(await p.evaluate(()=>{
   const original=location.href
   try{
    return [['?android','android'],['?android&lanVPN=1','android'],['?android&lanVPN=1','darwin'],['?lanVPN=1','android']].map(([query,platform])=>{
     history.replaceState(null,'',query)
     drawLANStatus({systemPlatform:platform,systemActive:false,systemReady:true})
     return !document.getElementById('lanSystem').hidden
    })
   }finally{history.replaceState(null,'',original)}
  }),[false,true,false,false])
  await p.fill('#lanIP','')
  await p.click('#lanAllocate')
  await p.waitForFunction(()=>document.querySelector('#lanIP').value==='10.91.1.1')
  await p.check('#lanAssist')
  assert(await p.locator('#lanManaged').isChecked())
  await p.click('#lanSave')
  await p.waitForFunction(()=>!document.querySelector('#lanSave').disabled)
  const saved=JSON.parse(fs.readFileSync(path.join(dir,'lan.json')))
  assert(saved.ManagedConfig.Assist&&saved.ManagedConfig.Managed&&!saved.Enabled)
  await p.click('#lanPolicyBox summary')
  p.once('dialog',d=>d.accept())
  await p.click('#lanEnroll')
  await p.waitForFunction(()=>document.querySelector('#lanPolicyNote').textContent.includes('本机已登记'))
  assert(await p.locator('#lanGrant').isDisabled())
  assert((await p.locator('#lanMembers').innerText()).includes('10.91.1.1'))
  await p.click('#lanPolicy')
  await p.waitForFunction(()=>document.querySelector('#lanPolicyNote').textContent.includes('本机已登记'))
  p.once('dialog',d=>d.accept())
  await p.click('#lanRelease')
  await p.waitForFunction(()=>document.querySelector('#lanAddressNote').textContent.includes('已释放'))
  await p.uncheck('#lanManaged')
  p.once('dialog',d=>d.accept())
  await p.fill('#lanIP','10.91.1.9')
  await p.click('#lanSave')
  await p.waitForFunction(()=>!document.querySelector('#lanSave').disabled)
  assert.equal(JSON.parse(fs.readFileSync(path.join(dir,'lan.json'))).IP,'10.91.1.9')
  await p.click('nav button[data-view="topology"]')
  await p.click('#runDiagnostic')
  await p.waitForFunction(()=>document.querySelector('#diagnosticResults').textContent.includes('8/8'))
  if(backupTest)assert((await p.locator('#diagnosticResults').innerText()).includes('端口 '+controlBackup))
  await p.click('nav button[data-view="all"]')
  if(backupTest){
   await p.click('#nodes [data-edit="nodes"]')
   const backup=p.locator('[data-path="relays.0.controlBackup"]')
   assert.equal(await backup.inputValue(),String(controlBackup))
   await p.click('#close')
   await p.locator('#drawer').waitFor({state:'hidden'})
  }
  await p.click('#routeRows [data-edit="0"]')
  const field=k=>p.locator('[data-path="routes.0.'+k+'"]')
  assert.equal(await field('protocol').inputValue(),'tcp')
  assert(!await field('compress').isChecked())
  await field('compress').check()
  await field('protocol').selectOption('udp')
  assert(await field('compress').isHidden())
  await field('protocol').selectOption('both')
  assert(!await field('compress').isChecked())
  await field('compress').check()
  await field('transport').selectOption('auto')
  await field('udpIdle').fill('45s')
  await p.click('#save')
  await p.locator('#drawer').waitFor({state:'hidden'})
  await p.getByText('本机入口 · TCP + UDP',{exact:true}).first().waitFor()
  const cfg=JSON.parse(fs.readFileSync(path.join(dir,'client.json')))
  assert.equal(cfg.relays[0].controlBackup,controlBackup)
  assert.equal(cfg.routes[0].compress,true)
  assert.equal(cfg.routes[0].protocol,'both')
  assert.equal(cfg.routes[0].transport,'auto')
  assert.equal(cfg.routes[0].udpIdle,'45s')
  async function echo(expected){
   const signal=AbortSignal.timeout(12500)
   client=net.connect(local,host)
   const reply=once(client,'data',{signal})
   client.write('hello')
   sender=dgram.createSocket('udp4')
   const packet=once(sender,'message',{signal})
   sender.send('datagram',local,host)
   const [[b],[d]]=await Promise.all([reply,packet])
   assert.equal(b.toString(),'hello')
   assert.equal(d.toString(),'datagram')
   await p.waitForFunction(mode=>flowData.filter(f=>f.status==='active'&&f.transport===mode&&f.download>0).length===2,expected)
   const views=await p.evaluate(()=>flowData.filter(f=>f.status==='active'))
   assert.deepEqual(views.map(v=>v.protocol).sort(),['tcp','udp'])
   assert.equal(views.find(v=>v.protocol==='udp').received,1)
   assert(!views.find(v=>v.protocol==='udp').compressed)
   assert(views.find(v=>v.protocol==='tcp').compressed)
   client.write(Buffer.alloc(16384,97))
   await p.waitForFunction(()=>flowData.some(f=>f.status==='active'&&f.savedBytes>1000))
  }
  await p.click('nav button[data-view="flows"]')
  async function verifyLease(port){
   await p.waitForFunction(({host,port})=>fetch('/api/state').then(r=>r.json()).then(s=>s.controls[host]===port),{host,port})
  }
  await echo('QUIC')
  if(backupTest)await verifyLease(controlBackup)
  await p.click('#searchToggle')
  await p.fill('#filter','net:udp transport:quic')
  const rows=p.locator('#flowRows tr[data-select]')
  await p.waitForFunction(()=>document.querySelectorAll('#flowRows tr[data-select]').length===1)
  assert.match(await rows.first().innerText(),/UDP/)
  await rows.first().click()
  const detail=p.locator('#flowDetail')
  await detail.getByText('已收到回包',{exact:true}).waitFor()
  assert.match(await detail.innerText(),/QUIC/)
  await p.setViewportSize({width:390,height:820})
  assert(await p.evaluate(()=>document.documentElement.scrollWidth<=innerWidth))
  await p.click('#flowDetail [data-close]')
  await p.waitForFunction(()=>!flowData.some(f=>f.protocol==='udp'&&f.status==='active'))
  await p.fill('#filter','net:tcp')
  await p.waitForFunction(()=>document.querySelector('#flowRows .flowProtocol')?.textContent==='TCP')
  await rows.first().click()
  await detail.getByText('分块压缩',{exact:true}).waitFor()
  assert.match(await detail.innerText(),/DEFLATE · 节省/)
  assert(await p.evaluate(()=>document.documentElement.scrollWidth<=innerWidth))
  client.destroy();sender.close();sender=null
  await p.fill('#filter','')
  await p.waitForFunction(()=>!flowData.some(f=>f.status==='active'))
  const exited=once(server,'exit')
  server.kill()
  await exited
  // Restore the previously unavailable primary, keeping the client running.
  start('server.json',{mode:'server',host,control:clientControl||control,ports:[data,data],routes:[{name:'echo',target:addr(target),protocol:'both'}]})
  await echo('TCP/TLS')
  if(backupTest)await verifyLease(clientControl)
  assert.deepEqual(errors,[])
  console.log('Dynamic relay, desktop and mobile UI, QUIC and TLS fallback passed')
 }finally{
  client?.destroy();sender?.close()
  if(browser)await browser.close()
  await Promise.all(children.map(async child=>{
   if(child.exitCode!==null||child.signalCode)return
   const done=once(child,'exit')
   child.kill()
   await done
  }))
  tcp.close();udp.close()
  fs.rmSync(dir,{recursive:true,force:true})
 }
}
main().catch(e=>{console.error(e);process.exitCode=1})
