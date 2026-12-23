// Run from the project root with playwright-core and Chrome. All requests are intercepted.
const {chromium}=require('playwright-core'),fs=require('fs'),assert=require('assert')
const read=name=>fs.readFileSync('web/'+name,'utf8')
const html=read('index.html').replace('<!--LIVE-->',()=>read('live.html')).replace('/*LIVE_JS*/',()=>read('live.js')).replace('/*LIVE_CSS*/',()=>read('live.css'))
;(async()=>{
 const browser=await chromium.launch({channel:'chrome',headless:true})
 try{
 const p=await browser.newPage({viewport:{width:1060,height:820}})
 p.setDefaultTimeout(5500)
 const errors=[]
 p.on('pageerror',e=>{console.log(e.message);errors.push(e.message)})
 await p.route('**/*',r=>r.abort())
 await p.route('http://portrelay.test/?app',r=>r.fulfill({contentType:'text/html',body:html}))
 await p.goto('http://portrelay.test/?app#topology')

 await p.evaluate(()=>{
  suspendStream()
  const key='127.0.0.1:13000',h='192.0.2.1',now=Date.now()/1000
  state={config:{routes:[{listen:key,name:'test',serverRoute:'xray',direct:'198.100.200.101:443'}]},rows:{[key]:{policy:{mesh:'adaptive'},upRate:0,downRate:0}}}
  state.config.relays=[{host:h,type:'tcp',ports:[8443,8443]}]
  state.mesh={capabilities:{},flows:[],paths:{},peerHealth:[{From:h,To:"192.0.2.2",MS:15,Failures:2,Success:5,Attempts:7,At:now}]}
  state.rows[key].active={}
  state.checks={[h]:{at:'12:30:40',ms:22}}
  state.bandwidth={[h]:{mbps:9.7,method:'https',at:now,peak:2.3,peakAt:now}}
  state.speedError={}
  drawMesh(state)
 })
 await p.locator('#peerHealth summary').click()
 assert((await p.locator('#peerHealthRows').innerText()).includes('连续失败 2 次'))
 await p.evaluate(()=>{state.mesh.peerHealth[0].At-=301;drawMesh(state)})
 assert(await p.locator('#peerHealth').isHidden())
 for(const width of [1060,390]){
  await p.setViewportSize({width,height:800})
  await p.evaluate(()=>{meshCache='';drawMesh(state)})
  const target=p.locator('.routePlot .destination')
  assert.equal(await target.locator('.subline').textContent(),'198.100.200.101')
  assert.equal(await target.locator('title').textContent(),'198.100.200.101:443')
  assert(await target.locator('.subline').evaluate(el=>{
   const box=el.getBoundingClientRect(),svg=el.ownerSVGElement.getBoundingClientRect()
   return box.right<=svg.right&&box.left>el.ownerSVGElement.querySelector('.relayCard rect').getBoundingClientRect().right
  }))
  const text=await p.locator('#meshPaths').innerText()
  for(const label of ['TCP 握手','22 ms','握手成功','业务峰值','原生 HTTPS','端口 8443','仅外部 TCP'])assert(text.includes(label),label)
  assert(!text.includes('管理通道'))
  assert(await p.evaluate(()=>document.documentElement.scrollWidth<=innerWidth))
 }
 await p.evaluate(()=>{
  state.checks['192.0.2.1'].error='timeout'
  state.speedError['192.0.2.1']='download'
  state.bandwidth['192.0.2.1'].at-=90000
  meshFilter='error'
  drawMesh(state)
 })
 const text=await p.locator('#meshPaths').innerText()
 for(const label of ['入口异常','1 天前','下载测速失败','timeout'])assert(text.includes(label),label)
 const samples=await p.evaluate(()=>[1,7,30].map(days=>{
  const at=Date.now()/1000-days*86400
  return results({host:'a'},{checks:{},bandwidth:{a:{mbps:10,at,sampleWeight:days===30?0:1}}})
 }))
 for(const [i,label] of ['1 天前','历史测速','仅历史记录'].entries()){
  assert(samples[i].includes(label)&&samples[i].includes('10.00 Mbps')&&!samples[i].includes('已过期'))
 }
 await p.evaluate(()=>{
  const h='192.0.2.2',key=$('meshRoute').value
  state.config.relays.push({host:h,control:12345})
  state.mesh.capabilities[h]='支持双跳'
  state.mesh.paths[key]={[h]:[{via:'',at:Date.now()/1000,source:'business',ms:19}]}
  meshFilter='all'
  drawMesh(state)
 })
 assert((await p.locator('#meshPaths').innerText()).includes('1 / 1 可达'))
 await p.evaluate(()=>{
  const list=state.mesh.paths[$('meshRoute').value]['192.0.2.2'],now=Date.now()/1000
  list.push({via:'192.0.2.3',at:now,ms:32,speedIncomplete:true,speedFailure:{reason:"读取超时",bytes:32768,expected:524288,ms:5321},mbps:5,speedAt:now-20})
  drawMesh(state)
 })
 assert((await p.locator('#meshPaths').innerText()).includes('上次 5.00 Mbps'))
 await p.locator('.netRow').filter({hasText:'192.0.2.3'}).first().click()
 assert((await p.locator('#meshPaths').innerText()).includes('最近测速读取超时 · 32 / 512 KiB · 5321 ms'))
 await p.evaluate(()=>{
  state.mesh.paths[$('meshRoute').value]['192.0.2.2'][1].speedAt-=3600
  drawMesh(state)
 })
 assert((await p.locator('#meshPaths').innerText()).includes('测速未完成'))
 await p.evaluate(()=>{state.mesh.paths[$('meshRoute').value]['192.0.2.2'].pop();drawMesh(state)})
 assert.deepEqual(await p.evaluate(()=>[
  meshDestination({direct:'[2001:db8::1]:443'}),
  meshDestination({alternate:'192.0.2.1:123',serverRoute:'test'}),
  meshDestination({serverRoute:'backend'}),meshDestination({name:'route'})
 ]),['2001:db8::1','192.0.2.1','backend','route'])
 await p.evaluate(()=>{
  meshPick=meshID('192.0.2.2','')
  state.mesh.linksFresh=true
  state.mesh.links={at:Date.now()/1000,interface:'en0',links:[
   {from:'local',to:'192.0.2.2',sent:24,arrived:12,returned:9,medianMS:17},
   {from:'192.0.2.2',to:'198.100.200.101',sent:24,arrived:0,returned:0,medianMS:0},
   {from:'local',to:'198.100.200.101',sent:24,arrived:24,returned:24,medianMS:7}
  ]}
  drawMesh(state)
 })
 await p.locator('#segmentPanel summary').click()
 const rows=p.locator('#segmentRows .segmentRow')
 assert.equal(await rows.count(),3)
 await p.locator('#segmentScope').selectOption({index:1})
 assert.equal(await rows.count(),2)
 for(const [index,loss] of ['62.5%','50.0%','25.0%'].entries()){
  await p.locator('#segmentMetric').selectOption({index})
  assert((await rows.first().innerText()).includes(loss))
 }
 assert((await rows.last().innerText()).includes('无样本'))
 await p.evaluate(()=>{state.mesh.linksFresh=false;drawMesh(state)})
 assert((await p.locator('#segmentStatus').innerText()).includes('已过期'))
 assert(await p.evaluate(()=>$('segmentPanel').open&&document.documentElement.scrollWidth<=innerWidth))
 for(const width of [1060,390]){
  await p.setViewportSize({width,height:800})
  await p.evaluate(()=>{
   const key=$('meshRoute').value,host='192.0.2.2',rest=['192.0.2.3','192.0.2.4','192.0.2.5']
   for(const h of rest)if(!state.mesh.capabilities[h]){
    state.config.relays.push({host:h,control:12345})
    state.mesh.capabilities[h]='TCP'
   }
   const via=rest.join(' → ')
   state.mesh.paths[key][host]=[{via,peerPort:54321,at:Date.now()/1000,ms:10}]
   state.rows[key].active={['中转 '+host+':12345 → '+via]:1}
   meshPick=meshID(host,via);meshFilter='live';meshCache='';drawMesh(state)
  })
  assert.equal(await p.locator('.relayCard.chosen').count(),4)
  assert.equal(await p.locator('button.netRow').count(),1)
  assert((await p.locator('.netDetails').innerText()).includes('192.0.2.3 · 54321'))
  assert(await p.evaluate(()=>document.documentElement.scrollWidth<=innerWidth))
 }
 for(const width of [1060,390]){
  await p.setViewportSize({width,height:800})
  await p.evaluate(()=>{
   const key=$('meshRoute').value,h='192.0.2.2',other='192.0.2.3'
   const base={listen:key,connected:1,protocol:'tcp',class:'小流量'}
   state.rows[key].active={}
   state.rows[key].selectionReason='指标接近，沿用近期入口'
   state.mesh.flows=[
    {...base,line:'直连',rule:'prefer',downRate:200,upRate:50},
    {...base,line:'中转 '+h+':12345 → '+other,decision:'节点负载分流',downRate:250},
    {...base,line:'聚合 '+h,decision:'大流量 · 剩余带宽优先',paths:[
      {host:h,active:true,UpRate:50,DownRate:350},
      {host:other,active:true,UpRate:100,DownRate:0},
      {host:'192.0.2.4',active:false,DownRate:500}]},
    {...base,line:'直连',end:1,downRate:999},
    {...base,line:'直连',listen:'other',downRate:999}]
   meshReadout=null;meshFilter='all';meshCache='';drawMesh(state)
  })
  const shares=p.locator('.netLive .netShare')
  assert.deepEqual((await shares.allTextContents()).sort(),['10.0%','25.0%','25.0%','40.0%'])
  const visible=await p.locator('#meshPaths').innerText()
  for(const label of ['节点负载分流','聚合辅助路径','指标接近，沿用近期入口','直连优先'])assert(visible.includes(label),label)
  assert(await p.evaluate(()=>document.documentElement.scrollWidth<=innerWidth))
  await p.evaluate(()=>{meshFilter='dual';drawMesh(state)})
  assert.deepEqual(await shares.allTextContents(),['25.0%'])
  await p.evaluate(()=>{state.mesh.flows=[{listen:$('meshRoute').value,connected:1,line:'直连'}];meshFilter='all';meshReadout=null;drawMesh(state)})
  assert.deepEqual(await shares.allTextContents(),['空闲'])
  await p.evaluate(()=>{
   state.mesh.flows=[{listen:$('meshRoute').value,connected:1,line:'中转 192.0.2.2:3456',change:{at:123456,reason:'大流量扩容 <test>'},sideHost:'192.0.2.3',sideActive:true,sideRate:700,downRate:900,upRate:100}]
   meshReadout=null;drawMesh(state)
  })
  assert.deepEqual((await shares.allTextContents()).sort(),['30.0%','70.0%'])
  await p.evaluate(()=>{
   meshPick=meshID('192.0.2.2','');pathHistory=null
   state.sampleAt=100000
   for(let i=0;i<34;i++){drawMesh(state);state.sampleAt+=2000}
  })
  assert(await p.locator('.pathTrend svg').isVisible())
  assert((await p.locator('.laneChange').innerText()).includes('大流量扩容 <test>'))
  assert(await p.evaluate(()=>{
   const a=pathHistory.paths.get(meshID('192.0.2.2',''))
   return a.length===31 && Math.abs(a.at(-1).down-200*8e-6)<1e-9 && document.documentElement.scrollWidth<=innerWidth
  }))
  await p.evaluate(()=>{state.pid=Number(state.pid||0)+1;drawMesh(state)})
  assert(await p.evaluate(()=>[...pathHistory.paths.values()].every(a=>a.length===1)))
  assert((await p.locator('.netLive').innerText()).includes('辅助下载'))
 }
 for(const width of [1060,390]){
  await p.setViewportSize({width,height:800})
  await p.evaluate(()=>{
   const r=state.config.routes[0],t=state.rows[r.listen]
   r.alternate='10.144.0.14:443';state.sampleAt+=2000
   t.attempts={['直连 '+r.direct]:{at:'12:32:34',error:'超时'},['备用直连 '+r.alternate]:{at:'12:32:35',ms:45}}
   state.mesh.flows=[{listen:r.listen,connected:1,line:'备用直连',downRate:2048}]
   meshFilter='all';drawMesh(state)
  })
  const lines=p.locator('.directPaths .netRow:not(.netLabels)')
  assert.equal(await lines.count(),2)
  assert((await lines.first().innerText()).includes('超时'))
  assert((await lines.last().innerText()).includes('45 ms'))
  await p.evaluate(()=>{
   const r=state.config.routes[0]
   const make=(listen,start,attempts)=>({listen,start,protocol:'tcp',attempts})
   const a={address:'直连 '+r.direct,ms:30},b={address:'备用直连 '+r.alternate,ms:45}
   state.mesh.recent=[make(r.listen,Date.now(),[a,b]),make(r.listen,Date.now(),[{...a,error:'failed'}]),make('other',Date.now(),[a]),make(r.listen,Date.now()-86400000,[a])]
   drawMesh(state)
  })
  await lines.first().click()
  assert.equal(await lines.first().getAttribute('aria-pressed'),'true')
  assert.equal(await p.locator('.directQuality .qualityBars span').count(),24)
  assert((await p.locator('.directQuality').innerText()).includes('50%（成功 1/2）'))
  await p.evaluate(()=>{meshCache='';drawMesh(state)})
  assert((await p.locator('.directQuality').innerText()).includes('50%（成功 1/2）'))
  await lines.last().click()
  assert((await p.locator('.directQuality').innerText()).includes('100%（成功 1/1）'))
  assert.equal(await p.locator('.routePlot .destination title').textContent(),'10.144.0.14:443')
  await p.locator('button.netRow[data-net-id*="|"]').first().click()
  assert.equal(await p.locator('.directQuality').count(),0)
  const primary=p.locator('[data-direct="直连"]'),alt=p.locator('[data-direct="备用直连"]')
  await primary.evaluate(el=>el.scrollIntoView({block:"center",behavior:"instant"}))
  const pt=await primary.locator('path').evaluate(path=>{
   const at=path.getPointAtLength(path.getTotalLength()*.37)
   const pt=at.matrixTransform(path.getScreenCTM())
   return [pt.x,pt.y+2]
  })
  await p.mouse.click(...pt)
  assert.equal(await primary.getAttribute('aria-pressed'),'true')
  assert((await p.locator('.netDetails').innerText()).includes('目标 · 直连'))
  await alt.locator('rect').click()
  assert.equal(await alt.getAttribute('aria-pressed'),'true')
  assert.equal(await p.locator('.pathTrend').count(),1)
  await primary.press('Enter')
  assert.equal(await primary.getAttribute('aria-pressed'),'true')
  await p.locator('[data-net-filter=direct]').click()
  assert.equal(await lines.count(),2)
  assert.equal(await p.locator('.routePlot .destination title').textContent(),'10.144.0.14:443')
  assert(await p.evaluate(()=>document.documentElement.scrollWidth<=innerWidth))
  await p.locator('[data-net-filter=live]').click()
  assert.equal(await lines.count(),1)
  await p.locator('[data-net-filter=error]').click()
  assert.equal(await lines.count(),1)
  await p.evaluate(()=>{state.mesh.flows=[];meshFilter='direct';drawMesh(state)})
  assert.equal(await lines.count(),2)
  assert((await lines.last().innerText()).includes('空闲'))
  assert(await p.evaluate(()=>{
   meshFilter='all';meshPick='直连';drawMesh(state)
   const plot=document.querySelector('.routePlot'),line=plot.querySelector('[data-direct="直连"]')
   const info=document.querySelector('.directQuality details')
   info.open=true
   const cert=$('cert'),selection=getSelection()
   setTextIfChanged(cert,'客户端证书 · 到期 2027-12-15　 /　端口轮换 · 5m')
   selection.selectAllChildren(cert)
   for(const active of [true,false]){
    state.mesh.flows=active?[{listen:$('meshRoute').value,connected:1,line:'直连',downRate:1024,change:{at:Date.now(),reason:'测试'}}]:[]
    state.sampleAt+=2100;drawMesh(state)
    setTextIfChanged(cert,cert.textContent)
    if(!plot.isConnected||!line.isConnected||!info.open||!info.isConnected||selection.toString()!==cert.textContent)return false
    if(document.querySelector('.netLive').hidden===active||line.getAttribute('aria-pressed')!=='true')return false
   }
   return true
  }))
 }
 for(const width of [390,920,1060,1280]){
  await p.setViewportSize({width,height:800})
  const heights=await p.evaluate(()=>[0,645,2806,1048575,1073741823].map(rate=>{
   const live={up:rate,down:rate}
   patchHTML(document.querySelector('.directPaths').parentNode,directTable([{label:'直连',address:'198.100.200.101:443',live,status:'13 连接',count:13,last:{at:'11:29:10',ms:241}}]))
   const cell=document.querySelector('.directRates')
   if(cell.scrollWidth>cell.clientWidth+1)throw Error('速率溢出 '+innerWidth+' '+cell.innerText)
   return cell.parentNode.offsetHeight
  }))
  assert.equal(new Set(heights).size,1)
 }

 assert.deepEqual(errors,[])
 console.log('External TCP topology passed')
 }finally{await browser.close()}
})()
