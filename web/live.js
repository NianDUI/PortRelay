// Keep live DOM nodes, focus and disclosure state across periodic updates.
const pagePositions=new Map()
// Reassigning even identical textContent destroys the browser's selection.
function setTextIfChanged(node,value){
 const text=String(value??'')
 if(node.textContent!==text)node.textContent=text
}
function patchHTML(root,html){
 const draft=root.cloneNode(false)
 draft.innerHTML=html
 function sync(node,next){
  if(node.nodeName!==next.nodeName||node.namespaceURI!==next.namespaceURI){
   node.replaceWith(next.cloneNode(true));return
  }
  if(node.nodeType!==1){
   if(node.nodeValue!==next.nodeValue)node.nodeValue=next.nodeValue
   return
  }
  // Particle transforms and opacity belong to the animation loop.
  if(node.matches('.dot-up,.dot-down')&&node.getAttribute('class')===next.getAttribute('class'))return
  if(node.isEqualNode(next))return
  for(const attr of [...node.attributes]){
   if(!next.hasAttribute(attr.name))node.removeAttribute(attr.name)
  }
  for(const attr of next.attributes){
   if(node.getAttribute(attr.name)!==attr.value)node.setAttribute(attr.name,attr.value)
  }
  reconcile(node,next)
 }
 function reconcile(parent,source){
  while(parent.childNodes.length>source.childNodes.length)parent.lastChild.remove()
  for(let i=0;i<source.childNodes.length;i++){
   const child=parent.childNodes[i],next=source.childNodes[i]
   if(child)sync(child,next)
   else parent.append(next.cloneNode(true))
  }
 }
 const opened=new Set([...root.querySelectorAll('.results[open]')].map(d=>d.dataset.host))
 for(const d of draft.querySelectorAll('.results'))d.open=opened.has(d.dataset.host)
 if(root.querySelector('.directQuality details[open]'))draft.querySelector('.directQuality details')?.setAttribute('open','')
 reconcile(root,draft)
}
function keepPosition(render){
 const y=window.scrollY,x=window.scrollX
 const anchor=y>0?[...document.querySelectorAll('.mapping,#nodeRows tr,#cards article,#groupRates .row,#utilities section,.netGraph,.directPaths,.pathTrend,.directQuality,.netRow[data-net-id]')].find(el=>{
  const rect=el.getBoundingClientRect()
  return rect.height && rect.bottom>0 && rect.top<innerHeight
 }):null
 const before=anchor?.getBoundingClientRect().top
 render()
 const offset=anchor?.isConnected?anchor.getBoundingClientRect().top-before:0
 if(Math.abs(window.scrollY-y-offset)>0.5||window.scrollX!==x)window.scrollTo(x,y+offset)
}
let flowData=[],statusKey='all',selectedID='',paused=false,flowRead=0,hover=false,queued=false
const states={all:'全部',active:'活跃',failed:'失败',closed:'已结束'}
const clock=t=>new Date(t).toLocaleTimeString('zh-CN',{hour12:false})
const elapsed=s=>[Math.floor(s/3600),Math.floor(s/60)%60,s%60].map(n=>String(n).padStart(2,'0')).join(':')
function flowProtocol(r){return r.protocol==='udp'?'UDP':'TCP'}
function pathText(r){return [flowProtocol(r),r.transport,labels[r.rule],r.decision,r.line,r.sideHost?'辅助下载 '+r.sideHost:''].filter(Boolean).join(' → ')}
function flowDetail(r){
 const pane=$('flowDetail')
 pane.hidden=!r
 if(!r)return
 const row=(name,v)=>'<div class="pair"><small>'+esc(name)+'</small><span>'+esc(v)+'</span></div>'
 const events=(r.attempts||[]).map(a=>'<div class="hop"><b>'+esc(a.address)+'</b><p>'+a.ms+' ms · '+esc(a.error||'成功')+'</p></div>').join('')
 const contributions=(r.paths||[]).map(p=>{
 const pct=Math.round(100*p.Down/Math.max(1,r.download))
 return '<div class="hop"><b>'+esc(p.host)+'</b> · '+(p.active?(p.host===r.mainDownload?'当前主力':'在线'):r.end?'已结束':'已释放')+'<p>↓ '+size(p.DownRate)+'/s · ↑ '+size(p.UpRate)+'/s</p><p>下载 '+size(p.Down)+' · '+pct+'%　上传 '+size(p.Up)+'</p><div class="load"><i style="width:'+Math.min(100,pct)+'%"></i></div></div>'
 }).join('')
 const saved=r.savedBytes||0
 const compression=r.compressed?row('分块压缩','DEFLATE · '+(saved<0?'增加 ':'节省 ')+size(Math.abs(saved))):''
 const datagrams=r.protocol==='udp'?row('报文状态',r.received?'已收到回包':r.sent?'已发出 · 暂无回包':'等待发送')+row('发送 / 接收',(r.sent||0)+' / '+(r.received||0)+' 个报文')+row('本机丢弃',(r.drops||0)+' 个报文'):''
 const hops=[r.source,r.name+' · '+r.listen,labels[r.rule],r.decision,r.line?.replace(/^聚合 /,'聚合首连 '),r.peer].filter(Boolean)
 patchHTML(pane,'<div class="row"><h3>连接详情</h3><button class="icon" data-dismiss="1">✕</button></div><h3>'+esc(r.target||r.name)+'</h3><p>'+states[r.status]+' · '+flowProtocol(r)+'</p>'+row('实际传输',r.transport||(r.paths?.length?'TCP/TLS · 聚合':'—'))+compression+datagrams+'<hr><b>连接路径</b><div class="track">'+hops.map(h=>'<div class="hop">'+esc(h)+'</div>').join('')+'</div>'+(contributions?'<hr><b>聚合路径 · 累计下载占比</b>'+(r.end?'':row('当前阶段',r.bulk?'大流量':'常规')+row('当前下载主力',r.mainDownload||'等待数据'))+'<div class="track">'+contributions+'</div>':'')+'<hr><b>地址与流量</b>'+row('建连时选路',r.decision||r.line)+row(r.end?'最后采样分类':'当前流量分类',r.class||'待采样')+(r.decision&&r.protocol!=='udp'?'<p>流量分类随速率变化，下载加速保留原 TCP 会话。</p>':'')+(r.sideHost?row('辅助下载节点',r.sideHost+(r.sideActive?' · 使用中':' · 已结束'))+row('辅助通道下载',size(r.sideBytes||0))+row('主通道下载',size(Math.max(0,r.download-(r.sideBytes||0)))):'')+row('大流量阈值',r.thresholdKBps?r.thresholdKBps.toFixed(1)+' KB/s':'—')+row('来源',r.source)+row('入口',r.listen)+row('配置目标',r.target||'由服务端指定')+row('实际对端',r.peer||'—')+row('上传',size(r.upload)+' · '+size(r.upRate)+'/s')+row('下载',size(r.download)+' · '+size(r.downRate)+'/s')+'<hr><b>时间线</b>'+row('开始',new Date(r.start).toLocaleString())+row('建连',r.connected?(r.connected-r.start)+' ms':'—')+row('持续',elapsed(r.seconds))+(r.end?row('结束',clock(r.end)):'')+'<div class="track">'+events+'</div><div class="tools"><button data-only="'+esc(r.name)+'">只看此映射</button>'+(r.status==='active'?'<button class="remove" data-close="'+esc(r.id)+'">断开连接</button>':'')+'</div>')
}
function matches(r,term){
 const fields={host:r.target,ip:[r.target,r.source,r.peer,r.listen].join(' '),exit:[r.line,...(r.paths||[]).map(p=>p.host)].join(' '),rule:pathText(r),net:flowProtocol(r),transport:r.transport||'',name:r.name}
 const [key,...rest]=term.split(':')
 const text=rest.length&&Object.hasOwn(fields,key)?fields[key]:Object.values(fields).join(' ')
 return String(text).toLowerCase().includes(rest.length&&Object.hasOwn(fields,key)?rest.join(':'):term)
}
function drawFlows(force=false){
 const terms=$('filter').value.toLowerCase().trim().split(/\s+/)
 const filtered=flowData.filter(r=>terms.every(t=>matches(r,t)))
 const rows=filtered.filter(r=>statusKey==='all'||r.status===statusKey)
 patchHTML($('flowTabs'),Object.keys(states).map(k=>'<button class="small '+(statusKey===k?'primary':'')+'" data-status="'+k+'">'+states[k]+' '+(k==='all'?filtered.length:filtered.filter(r=>r.status===k).length)+'</button>').join(''))
 const selected=rows.find(r=>r.id===selectedID)
 if(!window.getSelection()?.toString())flowDetail(selected)
 const box=$('flowRows')
 const order=new Map()
 if(!force&&(hover||box.scrollTop>0)){
 queued=true
 box.querySelectorAll('tr[data-select]').forEach((tr,i)=>order.set(tr.dataset.select,i))
 }
 const compact=[]
 for(const r of rows){
 const prev=compact.at(-1)
 if(r.status==='failed'&&prev?.status==='failed'&&prev.protocol===r.protocol&&prev.name===r.name&&prev.target===r.target&&r.attempts?.at(-1)?.error===prev.attempts?.at(-1)?.error&&r.start-prev.start<60000&&r.id!==selectedID&&prev.id!==selectedID){
 compact[compact.length-1]={...r,repeats:(prev.repeats||1)+1}
 }else compact.push(r)
 }
 const value=r=>sortBy==='total'?r.download+r.upload:r[sortBy]
 compact.sort((a,b)=>{
 const delta=(order.get(String(a.id))??Infinity)-(order.get(String(b.id))??Infinity)
 if(delta)return delta
 const va=value(a),vb=value(b)
 return (typeof va==='string'?va.localeCompare(vb):va-vb)*sortDir||b.start-a.start
 })
 const columns=[['name','映射'],['target','目标'],['line','出口'],['downRate','下载'],['upRate','上传'],['total','流量']]
 const title=columns.map(([k,n])=>'<th data-sort="'+k+'">'+n+(sortBy===k?(sortDir===1?' ↑':' ↓'):'')+'</th>').join('')
 const amount=v=>size(v).replace(/ /g,'').replace('iB','B').replace(/\.00(?=[KMG])/,'')
 const rowsHTML=compact.map(r=>{
 const line=r.paths?.length?(r.mainDownload||'聚合')+' · '+(r.end?r.paths.length:r.paths.filter(p=>p.active).length)+' 路':(r.line==='直连'?'DIRECT':r.line.replace(/^中转 /,''))+(r.sideActive?' ＋ '+r.sideHost:'')
 const active=r.status==='active'
 return '<tr data-select="'+r.id+'" class="'+(r.id===selectedID?'picked ':'')+(active?'':r.status==='failed'?'failed':'ended')+'"><td title="'+esc(r.name)+'"><span class="flowProtocol">'+flowProtocol(r)+'</span>'+esc(r.name)+'</td><td title="'+esc(r.target||r.name)+'">'+esc(r.target||r.name)+(r.repeats?' × '+r.repeats:'')+'</td><td><span class="outlet" title="'+esc(pathText(r))+'">'+(r.transport==='QUIC'?'QUIC · ':'')+esc(line)+'</span></td><td>'+amount(r.downRate)+'/s</td><td>'+amount(r.upRate)+'/s</td><td>'+amount(r.upload+r.download)+'</td><td>'+(active?'<button class="terminate" title="断开此连接" data-close="'+r.id+'"><svg width="16" height="16" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.6"><circle cx="10" cy="10" r="7.5"/><path d="M5 5l10 10"/></svg></button>':r.status==='failed'?'失败':'—')+'</td></tr>'
 }).join('')
 const html='<table><thead><tr>'+title+'<th></th></tr></thead><tbody>'+(rowsHTML||'<tr><td colspan="7" class="emptyFlow">暂无符合条件的连接</td></tr>')+'</tbody></table>'
 if(box._lastHTML!==html){
 const top=box.scrollTop,left=box.scrollLeft
 patchHTML(box,html)
 box._lastHTML=html
 if(box.scrollTop!==top)box.scrollTop=top
 if(box.scrollLeft!==left)box.scrollLeft=left
 }
 document.documentElement.style.setProperty('--extra',($('flowOptions').offsetHeight+$('flowSearch').offsetHeight)+'px')
}
let sortBy='downRate',sortDir=-1
$('flowRows').addEventListener('click',e=>{
 if(e.target.closest('button'))return
 const col=e.target.closest('[data-sort]'),row=e.target.closest('[data-select]')
 if(col){sortDir=sortBy===col.dataset.sort?-sortDir:-1;sortBy=col.dataset.sort}
 if(row)selectedID=row.dataset.select===selectedID?'':row.dataset.select
 drawFlows(true)
})
for(const [id,panel] of [['searchToggle','flowSearch'],['historyMenu','flowOptions']]){
 $(id).onclick=()=>{
 $(panel).hidden=!$(panel).hidden;$(id).classList.toggle('selected',!$(panel).hidden)
 if(panel==='flowSearch'&&!$(panel).hidden)$('filter').focus()
 drawFlows(true)
 }
}
async function fetchFlows(){
 if(paused||view!=='flows'||suspended())return
 const seq=++flowRead
 try{
 const response=await fetch('/api/connections?history=1')
 const rows=await response.json()
 if(seq!==flowRead||paused||view!=='flows')return
 flowData=rows;drawFlows()
 }catch{$('flowHint').textContent='读取失败，将自动重试'}
}
$('flowRows').onmouseenter=()=>{hover=true}
$('flowRows').onmouseleave=()=>{hover=false;if(queued&&!$('flowRows').scrollTop){queued=false;drawFlows(true)}}
$('filter').oninput=()=>drawFlows(true)
$('pause').onclick=()=>{paused=!paused;$('pause').textContent=paused?'继续刷新':'暂停刷新';subscribe()}
$('clearHistory').onclick=async()=>{
 if(!confirm('清空已结束和失败的连接记录？活跃连接将保留。'))return
 await command('/api/clear');flowData=flowData.filter(r=>r.status==='active');drawFlows(true)
}
$('flows').addEventListener('click',e=>{
 const b=e.target.closest('button')
 if(!b)return
 const d=b.dataset
 if(d.status)statusKey=d.status
 else if(d.select)selectedID=d.select
 else if(d.dismiss)selectedID=''
 else if(d.only)$('filter').value='name:'+d.only
 else return
 drawFlows(true)
})

function mb(value){return (value||0).toFixed(2)+' Mbps'}
function nodeSwitch(n){
 const action=(n.disabled?'启用':'停用')+' '+n.host
 return '<button class="runSwitch" role="switch" aria-label="'+esc('中转节点 '+n.host)+'" title="'+esc(action)+'" aria-checked="'+!n.disabled+'" data-relay="'+esc(n.host)+'"></button>'
}
$('nodeRows').addEventListener('click',async event=>{
 const button=event.target.closest('button[data-relay]')
 if(!button||busy||!state)return
 const cfg=structuredClone(state.config),node=cfg.relays.find(n=>n.host===button.dataset.relay)
 if(!node)return
 node.disabled=!node.disabled
 if(node.disabled){
  const blocked=cfg.routes.filter(r=>!r.disabled&&((r.policy?.direct||cfg.policy.direct)==='relay'||(!r.direct&&!r.alternate))&&!cfg.relays.some(n=>!n.disabled&&(n.type!=='tcp'||n.route===r.name)))
  if(blocked.length){
   clearTimeout(toastTimer)
   $('toast').textContent=blocked.map(r=>r.name).join('、')+' 至少需要一个中转节点，无法停用'
   toastTimer=setTimeout(()=>$('toast').textContent='',4500)
   return
  }
 }
 busy=true
 button.disabled=true
 clearTimeout(toastTimer)
 try{
  const response=await fetch('/api/config',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save','X-Config-Version':state.versionTag},body:JSON.stringify(cfg)})
  if(!response.ok)throw Error(await response.text())
  $('toast').textContent=node.host+(node.disabled?' 已停用，已有连接保持原线路':' 已启用，可供新连接使用')
 }catch(e){$('toast').textContent=e.message}
 finally{
  let snapshot
  try{
   const r=await fetch('/api/state',{signal:AbortSignal.timeout(3000)})
   if(r.ok)snapshot=await r.json()
  }catch{}
  busy=false;button.disabled=false
  toastTimer=setTimeout(()=>$('toast').textContent='',3500)
  if(snapshot)receiveState(snapshot)
  else refresh()
 }
})
function bandwidth(n,s){
 if(n.disabled)return '<small>不参与新连接</small>'
 const x=s.bandwidth[n.host]||{},load=Math.max(x.up||0,x.down||0),percent=x.limit?Math.round(100*load/x.limit):0
 const cap=x.limit?percent+'%'+(x.forced?' · 强制分流':x.busy?' · 负载分流':''):'上限未知'
 return '<div class="loadInfo"><b>'+cap+'</b><small><span>↑ '+mb(x.up)+'</span><span>↓ '+mb(x.down)+'</span></small>'+
 (x.limit?'<div class="load"><i class="'+(x.busy?'high':'')+'" style="width:'+Math.min(100,percent)+'%"></i></div>':'')+'</div>'
}
const sampleMethod=x=>x.method==='https'?'原生 HTTPS':x.method==='vless'?'VLESS 下载':'下载测速'
function speedAge(at,now=Date.now()/1000){
 const days=at?Math.floor((now-at)/86400):0
 return days>=30?'仅历史记录':days>=7?'历史测速 · '+days+' 天前':days>=1?days+' 天前':''
}
function results(n,s){
 if(n.disabled)return ''
 const check=s.checks[n.host],x=s.bandwidth[n.host]||{}
 const tcp=n.type==='tcp',failed=!!s.speedError?.[n.host],age=speedAge(x.at)
 const method=sampleMethod(x)
 const rate=n.mbps?mb(n.mbps)+' 配置':x.mbps?(failed?'上次 ':'')+mb(x.mbps)+(age?' · '+age:''):tcp&&x.peak?'观测 '+mb(x.peak):'未测速'
 const label=check?.at?check.at+' · '+(check.error?'失败':check.ms+' ms'):'未检测'
 const upload=x.uploadMbps?'↑ '+mb(x.uploadMbps)+' · '+new Date(x.uploadAt*1000).toLocaleString():''
 const exits=Object.entries(s.rows||{}).flatMap(([addr,r])=>{
 const v=r.exitSpeeds?.[n.host]
 if(!v)return []
 if(v.Unsupported)return [addr+' · 聚合出口未协商测速，沿用中转测速']
 const fail=v.FailedAt>=v.At&&v.FailedAt?'最近探测未完成或出口不支持 · ':''
 return [addr+' 至聚合出口 · '+fail+(v.At?'↓ '+mb(v.Down)+' · ↑ '+mb(v.Up)+' · 往返 '+v.RTT.toFixed(1)+' ms · 抖动 '+v.Jitter.toFixed(1)+' ms · '+new Date(v.At*1000).toLocaleString():'暂无测速')]
 })
 const e=x.egress
 const shared=e?.totalMbps?['节点总出站估计 '+mb(e.totalMbps),'预计负载 '+mb(e.forecastMbps),e.reservedMbps?'建议上传预留 '+mb(e.reservedMbps):'无上传预留'].join(' · '):''
 const detail=[...exits,shared,upload,tcp?'TCP 握手 · '+label:'',failed?'本次测速失败':'',x.peak?'业务峰值 '+mb(x.peak)+' · 5 秒均值 · '+new Date(x.peakAt*1000).toLocaleString():'',x.limit?'有效带宽 '+mb(x.limit):'',x.thresholdKBps?'大流量阈值 '+x.thresholdKBps.toFixed(1)+' KB/s':'',check?.at?'检测 '+check.at:'',x.at?method+' '+mb(x.mbps)+' · '+new Date(x.at*1000).toLocaleString():'',n.mbps?'配置 '+mb(n.mbps):'',x.firstMS?'响应头耗时 '+x.firstMS+' ms':'',!n.mbps&&x.mbps&&x.sampleWeight<1?'测速权重 '+Math.round(x.sampleWeight*100)+'%':''].filter(Boolean)
 return '<details class="results" data-host="'+esc(n.host)+'"><summary title="'+esc(detail.join(' · '))+'">'+esc((tcp?'TCP ':'')+label)+' · <strong>'+esc(upload?'↓ '+rate+' · ↑ '+mb(x.uploadMbps):rate)+'</strong></summary>'+detail.map(v=>'<small>'+esc(v)+'</small>').join('')+'</details>'
}
function speedButton(n,s){
 return '<button class="small" data-speed="'+esc(n.host)+'" '+(n.disabled||Object.keys(s.testing).length?'disabled':'')+'>'+(s.testing[n.host]?'测速中…':'测速')+'</button>'
}
async function measure(host){
 if(!state||busy)return
 const node=state.config.relays?.find(n=>n.host===host)
 const mode=state.externalModes?.[host]
 if(mode==='invalid'){alert('请检查本机 speed-helper.json 文件格式');return}
 const tip=node?.type==='tcp'?mode==='https'?'通过该节点的固定端口向本机配置的 HTTPS 服务请求 256 KiB 数据，验证服务证书。':'临时启动 mihomo，读取本机 FlClash 中与节点匹配的 VLESS 配置，通过 PortRelay 访问 Cloudflare 下载 256 KiB 测试数据。':'逐台测速，每台最多下载 8 MiB、上传 512 KiB，另对每个聚合出口下载 256 KiB、上传 512 KiB。旧节点仅测下载。'
 if(!confirm(tip+' 继续吗？'))return
 try{await command('/api/speed?host='+encodeURIComponent(host)+'&mode='+encodeURIComponent(mode||''));await refresh()}
 catch(e){$('toast').textContent=e.message;setTimeout(()=>$('toast').textContent='',4000)}
}
document.addEventListener('click',e=>{
 const b=e.target.closest('[data-speed]')
 if(b)measure(b.dataset.speed)
})
function listenerCount(s){
 return s.config.routes.filter(r=>s.rows[r.listen]?.listening??(!r.disabled&&s.forwarding!==false)).length
}
function renderPower(s){
 const supported=typeof s.forwarding==='boolean'
 $('relayPower').hidden=$('runtimePrefs').hidden=!supported
 if(!supported)return
 const on=s.forwarding
 const count=listenerCount(s)
 $('powerState').textContent=on?'转发已开启':'转发已关闭'
 $('powerHint').textContent=on?(count?count+' 个映射正在监听':'暂无启用的端口映射'):'端口已释放，仍可管理配置'
 $('powerButton').lastElementChild.textContent=on?'关闭':'开启'
 for(const id of ['powerButton','toolPower'])$(id).setAttribute('aria-checked',String(on))
 $('loginRow').hidden=!s.startLabel
 $('loginLabel').textContent=s.startLabel||'开机自启'
 $('loginSwitch').setAttribute('aria-checked',String(s.autoStart))
}
async function changeRuntime(key){
 if(!state||busy)return
 const next=!state[key]
 if(key==='forwarding'&&!next&&Object.values(state.rows).some(r=>Object.keys(r.active||{}).length)&&!confirm('关闭转发将断开现有连接并停止所有端口监听，继续吗？'))return
 const buttons=[$('powerButton'),$('toolPower'),$('loginSwitch')]
 buttons.forEach(b=>b.disabled=true)
 try{
  await command('/api/runtime',{[key]:next})
  const response=await fetch('/api/state',{cache:'no-store'})
  if(!response.ok)throw Error('无法读取当前状态')
  receiveState(await response.json())
 }catch(err){alert(err.message)}
 finally{buttons.forEach(b=>b.disabled=false)}
}
$('powerButton').onclick=$('toolPower').onclick=()=>changeRuntime('forwarding')
$('loginSwitch').onclick=()=>changeRuntime('autoStart')
function updateTools(s){
 if(view==='utilities'&&s.lanRuntime&&!$('lanEditor').hidden&&!$('lanSave').disabled){drawLANStatus(s.lanRuntime);discoverIfVisible()}
 const nodes=s.config.relays||[]
 patchHTML($('toolRates'),nodes.map(n=>'<div '+(n.disabled?'data-inactive ':'')+'class="row rateRow"><div class="nodeName">'+esc(n.host)+'<p>'+esc(s.interfaces[n.host]||'未启用')+'</p></div>'+bandwidth(n,s)+results(n,s)+speedButton(n,s)+'</div>'+(s.speedError[n.host]?'<p class="error">'+esc(s.speedError[n.host])+'</p>':'')).join(''))
 $('toolInfo').textContent='PID '+s.pid+' · '+s.config.web+' · '+s.certificate
 $('helper').textContent='外部 TCP 检测仅测握手。业务峰值取近 6 小时内最高的连续 5 秒平均速率。手动测速可在本机 speed-helper.json 指定 HTTPS 下载地址，仅适用于转发到该 HTTPS 服务的端口。VLESS 测速临时使用 mihomo。'
}
$('toolProbe').onclick=()=>$('probe').click()
$('toolSpeed').onclick=()=>measure('')
// Reload the WebView only. Keep navigation state, never form contents.
let resumePage=history.state?.portRelayPage
if(resumePage)history.replaceState(null,'')
$('refreshPage').onclick=()=>{
 if(busy||syncWorking||meshBusy){$('toast').textContent='操作进行中，请稍后刷新';return}
 if((dirty||!$('lanEditor').hidden||!$('inviteBox').hidden||$('pairToken').value)&&!confirm('刷新会关闭编辑区，未保存的内容将丢失。继续吗？'))return
 const snapshot={view,x:scrollX,y:scrollY,narrow:document.body.classList.contains('narrow')}
 if(view==='topology')Object.assign(snapshot,{key:$('meshRoute').value,sort:$('meshSort').value,filter:meshFilter,pick:meshPick})
 history.replaceState({portRelayPage:snapshot},'','#'+view)
 location.reload()
}
$('toolRestart').onclick=()=>$('restart').click()
$('toolDisconnect').onclick=()=>$('disconnect').click()
$('export').onclick=()=>{
 if(!state)return
 const a=document.createElement('a')
 a.href=URL.createObjectURL(new Blob([JSON.stringify(state.config,null,2)],{type:'application/json'}))
 a.download='portrelay-client.json';a.click();setTimeout(()=>URL.revokeObjectURL(a.href),3000)
}
$('import').onclick=()=>$('file').click()
$('file').onchange=async e=>{
 const f=e.target.files[0]
 if(!f)return
 try{
 if(f.size>1048576)throw Error('文件超过 1 MiB')
 const cfg=JSON.parse(await f.text())
 if(!confirm('用导入配置替换当前映射和中转节点？'))return
 await command('/api/config',cfg)
 await refresh()
 $('toast').textContent='配置已应用'
 }catch(err){$('toast').textContent=err.message}
 finally{e.target.value='';setTimeout(()=>$('toast').textContent='',5000)}
}

let stream=null,streamDevices=false,streamMesh=false,streamFlows=false,streamReady=false,previousFrame=null,historyTimes=[]
const nodeSamples=new Map()
function recordNodes(s,prev){
 const t=s.sampleAt
 if(!t)return
 if(!prev||prev.pid!==s.pid||t<prev.sampleAt)nodeSamples.clear()
 const hosts=new Set()
 for(const n of s.config.relays||[]){
  const x=s.bandwidth[n.host]
  if(n.disabled||!x)continue
  hosts.add(n.host)
  const a=nodeSamples.get(n.host)||[]
  if(t!==a.at(-1)?.t)a.push({t,up:x.up||0,down:x.down||0})
  while(a.length>150||a[0].t<t-60000)a.shift()
  nodeSamples.set(n.host,a)
 }
 for(const h of nodeSamples.keys())if(!hosts.has(h))nodeSamples.delete(h)
}
function nodeTrend(n){
 if(view!=='nodes'||n.disabled)return ''
 return trafficTrend(nodeSamples.get(n.host)||[])
}
function trafficTrend(a){
 const end=a.at(-1)?.t
 let peak=0
 for(const p of a)peak=Math.max(peak,p.up,p.down)
 const line=k=>'<path class="'+k+'" vector-effect="non-scaling-stroke" d="'+a.map((p,i)=>
  (i&&p.t-a[i-1].t<3000?'L':'M')+(300-(end-p.t)/200).toFixed(1)+' '+(41-38*p[k]/(peak||1)).toFixed(1)).join(' ')+'"/>'
 return '<div class="nodeTrend"><svg viewBox="0 0 300 44" preserveAspectRatio="none" aria-label="近 60 秒上传和下载趋势" role="img"><path stroke="var(--line)" d="M0 3H300M0 22H300M0 41H300"/>'+line('up')+line('down')+'</svg><small>近 60 秒 · 峰值 '+mb(peak)+'</small></div>'
}
function receiveState(s){
 if(busy)return
 const prev=previousFrame,dt=(s.sampleAt-prev?.sampleAt)/1000
 if(dt>0.1&&dt<3&&prev.pid===s.pid){
  const rate=(a,b)=>Math.round(Math.max(0,a-b)/dt)
  for(const [key,r] of Object.entries(s.rows)){
   const old=prev.rows[key]
   if(old){r.upRate=rate(r.upload,old.upload);r.downRate=rate(r.download,old.download)}
  }
  for(const [host,x] of Object.entries(s.bandwidth)){
   const old=prev.bandwidth[host]
   if(old){x.up=rate(x.totalUp,old.totalUp)*8e-6;x.down=rate(x.totalDown,old.totalDown)*8e-6}
  }
 }
 recordNodes(s,prev)
 if(s.sampleAt)previousFrame=s
 state=s;renderPower(s)
 $('live').textContent=s.forwarding===false?'转发已关闭':'核心运行中';$('live').className=s.forwarding===false?'off':''
 if(resumePage?.narrow)document.body.classList.add('narrow')
 keepPosition(()=>dashboard(s))
 if(resumePage&&(view!=='topology'||s.mesh)){
  if(resumePage.view===view)window.scrollTo(resumePage.x,resumePage.y)
  resumePage=null
 }
}
let remoteTarget='',remoteTimer,remoteController,remoteNonce='',permissionBusy=false
let fallbackTimer=null,pageAway=false
function suspended(){return window.relaySuspended||document.hidden||pageAway}
function suspendStream(){
 closeRemote()
 stopMesh()
 clearInterval(fallbackTimer);fallbackTimer=null
 stream?.close();stream=null;streamReady=false;previousFrame=null;flowRead++
}
window.setRelayVisible=visible=>{
 window.relaySuspended=!visible
 if(visible)setTimeout(()=>refreshWeb(),500)
 scheduleRelease()
 subscribe()
}
function subscribe(){
 if(view!=='topology')stopMesh()
 if(view!=='devices')closeRemote()
 const wantFlows=view==='flows'&&!paused
 if(suspended()){suspendStream();return}
 if(fallbackTimer===null)fallbackTimer=setInterval(checkStream,2000)
 const wantMesh=view==='topology',wantDevices=view==='devices'
 if(stream&&streamFlows===wantFlows&&streamMesh===wantMesh&&streamDevices===wantDevices)return
 streamDevices=wantDevices
 streamMesh=wantMesh
 stream?.close();streamReady=false;streamFlows=wantFlows
 if(!window.EventSource){refresh();fetchFlows();return}
 const source=stream=new EventSource('/api/events'+(wantFlows?'?flows=1':wantMesh?'?mesh=1&flows=1':wantDevices?'?devices=1':''))
 let closed=[]
 source.onmessage=e=>{
  if(source!==stream)return
  const s=JSON.parse(e.data)
  streamReady=true
  if(s.connections){
   const f=s.connections
   if(f.reset||f.closed.length)closed=f.reset?f.closed:closed.concat(f.closed).slice(-2000)
   if(wantMesh){
    s.mesh.flows=f.active
    s.mesh.recent=closed
   }
   delete s.connections
   if(!paused&&view==='flows'){
    flowRead++
    flowData=closed.concat(f.active).sort((a,b)=>a.start-b.start||a.id.localeCompare(b.id))
    drawFlows()
   }
  }
  receiveState(s)
 }
 source.onerror=()=>{
  if(source!==stream)return
  if(wantMesh)stopMesh()
  streamReady=false
  if(source.readyState===EventSource.CLOSED)stream=null
  refresh();fetchFlows()
 }
}
document.addEventListener('visibilitychange',subscribe)
window.addEventListener('pagehide',()=>{pageAway=true;suspendStream()})
window.addEventListener('pageshow',()=>{pageAway=false;subscribe()})
function checkStream(){
 if(suspended()||streamReady)return
 if(!stream&&window.EventSource)subscribe()
 refresh();fetchFlows()
}

let meshBusy=false,meshErrors={},meshNote='',meshPick='',meshKey='',meshFilter='all',meshCache=''
const meshMS=n=>n>0?Math.max(1,Math.round(n))+' ms':'—'
const meshNodes=p=>p?[p.host,...(p.via?p.via.split(' → '):[])]:[]
const meshID=(host,via)=>host+'|'+via
function meshTraffic(s,key){
 const byPath=new Map(),direct=new Map()
 let count=0,change=null
 for(const f of s.mesh?.flows||[]){
  if(f.listen!==key||!f.connected||f.end)continue
  count++
  if(f.change?.at>(change?.at||0))change=f.change
  function record(v,reason){
   if(reason){
    v.reasons??=[]
    if(!v.reasons.includes(reason))v.reasons.push(reason)
   }
   const label=[f.protocol?.toUpperCase(),f.transport].filter((x,i,a)=>x&&a.indexOf(x)===i).join(' / ')
   v.protocols??=[]
   if(label&&!v.protocols.includes(label))v.protocols.push(label)
  }
  function add(host,via,up,down,bond=false,side=false){
   const id=meshID(host,via),v=byPath.get(id)||{count:0,up:0,down:0,bond:0,bulk:0,small:0}
   v.count++;v.up+=up||0;v.down+=down||0
   if(bond)v.bond++
   if(f.bulk||f.class?.includes('大流量'))v.bulk++
   else if(f.class==='小流量')v.small++
   record(v,side?'辅助下载':bond&&f.line!=='聚合 '+host?'聚合辅助路径':f.decision)
   byPath.set(id,v)
  }
  if(f.paths?.length){
   for(const lane of f.paths)if(lane.active)add(lane.host,'',lane.UpRate,lane.DownRate,true)
  }else if(f.line.startsWith('中转 ')){
   const [addr,...rest]=f.line.slice(3).split(' → '),via=rest.join(' → ')
   const side=f.sideHost?Math.min(f.sideRate||0,f.downRate||0):0
   if(side||f.sideActive&&f.sideHost)add(f.sideHost,'',0,side,false,true)
   add(addr.slice(0,addr.lastIndexOf(':')).replace(/^\[|\]$/g,''),via,f.upRate,(f.downRate||0)-side)
  }else if(f.line.includes('直连')){
   const v=direct.get(f.line)||{count:0,up:0,down:0}
   v.count++;v.up+=f.upRate||0;v.down+=f.downRate||0;record(v,f.line==='备用直连'?'主直连未采用':f.rule==='only'?'仅直连':'直连优先');direct.set(f.line,v)
  }
 }
 return {count,byPath,direct,change}
}
const meshRates=v=>'↓ '+size(v.down||0)+'/s　↑ '+size(v.up||0)+'/s'
function meshRows(s,key,hosts,active,now,traffic=meshTraffic(s,key)){
 const rows=[]
 const externals=new Map((s.config.relays||[]).filter(n=>n.type==='tcp').map(n=>[n.host,n]))
 for(const host of hosts){
  const external=externals.get(host)
  const stats=new Map((s.mesh?.paths?.[key]?.[host]||[]).map(x=>[x.via,x]))
  const live=new Map()
  for(const [label,count] of Object.entries(active||{})){
   if(!label.startsWith('中转 '+host+':')&&!label.startsWith('中转 ['+host+']:'))continue
   const via=label.split(' → ').slice(1).join(' → ')
   if(via&&!via.split(' → ').every(h=>hosts.includes(h)))continue
   live.set(via,(live.get(via)||0)+count)
  }
  const vias=new Set(['',...stats.keys(),...live.keys()])
  for(const id of traffic.byPath.keys())if(id.startsWith(host+'|'))vias.add(id.slice(host.length+1))
  for(const via of vias){
   const v=traffic.byPath.get(meshID(host,via))||{}
   v.transports=s.bandwidth?.[host]?.transports
   const x=stats.get(via)||{},count=v.count||live.get(via)||0
   if(external){
    if(via)continue
    const check=s.checks?.[host],error=check?.error||''
    const status=error?'入口异常':check?.at?'握手成功':check?'检测中':'未检测'
    const {mbps,method,at,peak,peakAt}=s.bandwidth?.[host]||{}
    rows.push({id:meshID(host,''),host,via,x:{},...v,count,status,error,speed:0,ok:false,bad:!!error,
     external:{port:external.ports?.[0],mbps,method,at,peak,peakAt,age:speedAge(at,now),failed:!!s.speedError?.[host]}})
    continue
   }
   const stale=!!x.at&&now-x.at>300
   const probe=s.mesh?.probes?.[key]?.[host]
   const q=!via&&s.mesh?.quality?.[key]?.[host]
   const quality=q&&now-q.at<300?{...q,fresh:!!q.lastAck&&now-q.lastAck<15}:null
   const entryError=probe?(now-probe.at<300&&probe.at>=(x.at||0)?probe.error:''):meshErrors[host]
   const error=entryError||x.error||(!probe&&!x.at&&!via?s.checks?.[host]?.error:'')
   const status=entryError||(!probe&&!x.at&&!via&&s.checks?.[host]?.error)?'入口异常':stale?'已过期':error?'失败':x.at?'可达':'待检测'
   const speed=via&&x.mbps>0&&now-x.speedAt<3600?x.mbps:0
   rows.push({id:meshID(host,via),host,via,x,probe,quality,...v,count,status,error,speed,ok:status==='可达',bad:status==='失败'||status==='入口异常'})
  }
 }
 return rows
}
// Duration is for a complete route, not an individual hop.
const motionStops=[[10,4],[100,3],[500,2],[1024,1.5],[5120,1],[10240,.6]]
function meshPeriod(bytes){
 const k=bytes/1024
 if(!k)return Infinity
 for(let i=1;i<motionStops.length;i++){
  const [lo,a]=motionStops[i-1],[hi,b]=motionStops[i]
  if(k<=hi)return a+(b-a)*Math.max(0,Math.log(k/lo)/Math.log(hi/lo))
 }
 return .6
}
const reduceMesh=matchMedia('(prefers-reduced-motion: reduce)')
let meshFrame=0,meshLast=0,meshClock=0,meshDots=new Map(),meshLayout=''
function stopMesh(){
 cancelAnimationFrame(meshFrame)
 meshFrame=meshLast=meshClock=0
 meshDots.clear();meshReadout=null
 meshCache=''
}
function meshTick(now){
 meshFrame=0
 if(suspended()||view!=='topology'||reduceMesh.matches)return
 // Keep the phase across snapshots and cap the drawing rate on high-refresh displays.
 if(meshClock&&now<meshClock-1){meshFrame=requestAnimationFrame(meshTick);return}
 meshClock=Math.max(now,meshClock)+1000/30
 const dt=Math.min(100,now-meshLast)
 meshLast=now
 let running=false
 for(const d of meshDots.values()){
  if(!d.speed&&!d.alpha)continue
  d.alpha=d.speed?Math.min(1,d.alpha+dt/300):Math.max(0,d.alpha-dt/1200)
  if(d.speed)d.velocity+=(d.speed-d.velocity)*(1-Math.exp(-dt/200))
  d.phase=(d.phase+d.velocity*dt/1000)%1
  const pos=d.track.getPointAtLength((d.reverse?1-d.phase:d.phase)*d.length)
  d.el.setAttribute('transform','translate('+pos.x+' '+pos.y+')')
  d.el.style.opacity=d.alpha
  running=true
 }
 if(running)meshFrame=requestAnimationFrame(meshTick)
 else meshLast=meshClock=0
}
function animateMesh(){
 const root=$('meshPaths'),plot=root.querySelector('.routePlot')
 const layout=plot?.dataset.layout||''
 if(layout!==meshLayout){
  if(plot&&!reduceMesh.matches&&plot.animate)plot.animate([{opacity:.15},{opacity:1}],{duration:meshLayout?500:300})
  meshLayout=layout
 }
 if(suspended()||view!=='topology'||reduceMesh.matches)return
 const dots=new Map(),now=performance.now()
 for(const track of root.querySelectorAll('.motionTrack')){
  const key=track.dataset.track
  for(const dir of ['up','down']){
   const id=key+dir,speed=1/meshPeriod(+track.dataset[dir]),prev=meshDots.get(id)
   if(!speed&&!prev?.alpha)continue
   const d=prev||{phase:dir==='down'?.17:.02,velocity:speed,alpha:0,reverse:dir==='down'}
   d.speed=speed;d.track=track;d.length=track.getTotalLength()
   d.el=track.parentNode.querySelector('.dot-'+dir)
   dots.set(id,d)
  }
 }
 meshDots=dots
 if(meshFrame)return
 meshClock=0
 if(!meshLast)meshLast=now
 meshTick(now)
}
reduceMesh.addEventListener('change',()=>{stopMesh();if(view==='topology'&&state?.mesh)drawMesh(state)})
// Keep readouts on a shared clock, independent of particle animation and UI redraws.
const meshReadoutMs=2000
let meshReadout=null
function updateMeshReadout(key,at,t,traffic){
 if(!meshReadout||meshReadout.key!==key||at<meshReadout.last||at-meshReadout.last>meshReadoutMs){
  meshReadout={key,last:at,until:at+meshReadoutMs,values:new Map()}
 }
 const clock=meshReadout,dt=at-clock.last,commit=at>=clock.until
 const next=new Map()
 function sample(id,up=0,down=0){
  const v=clock.values.get(id)||{up,down,sumUp:0,sumDown:0,ms:0}
  v.sumUp+=up*dt;v.sumDown+=down*dt;v.ms+=dt
  if(commit&&v.ms){
   v.up=Math.round(v.sumUp/v.ms);v.down=Math.round(v.sumDown/v.ms)
   v.sumUp=v.sumDown=v.ms=0
  }
  next.set(id,v)
 }
 sample(key,t.upRate,t.downRate)
 for(const paths of [traffic.byPath,traffic.direct]){
  for(const [id,p] of paths)sample(key+id,p.up,p.down)
 }
 clock.values=next;clock.last=at
 if(commit)clock.until=at+meshReadoutMs
 return clock.until
}
function rateText(key,v,cls=''){
 const value=meshReadout.values.get(key)||v
 return '<span class="'+cls+'" data-rate-key="'+esc(key)+'" title="每 2 秒更新一次平均速率">'+meshRates(value)+'</span>'
}
// Compute shares on the same clock as the displayed rates. Filtering or
// previewing a path must not change the denominator.
function meshShares(key,traffic){
 const rates=new Map()
 let total=0
 for(const paths of [traffic.byPath,traffic.direct])for(const [id,path] of paths){
  const v=meshReadout.values.get(key+id)||path
  const bytes=v.up+v.down
  rates.set(id,bytes)
  total+=bytes
 }
 return (id,path,label)=>{
  const rate=rates.get(id)||0
  const pct=total?rate*100/total:0
  const share=!total?'空闲':pct>0&&pct<0.1?'<0.1%':pct.toFixed(1)+'%'
  const reasons=path.reasons||[]
  const reason=reasons.length>1?'多种策略':reasons[0]||''
  return '<b>'+esc(label)+'<small class="netWhy" title="'+esc(reasons.join(' / '))+'">'+esc(reason)+'</small></b>'+
   '<span class="netShare" title="此路径占本映射全部活跃路径上下行合计速率的比例">'+esc(share)+'<i style="width:'+pct+'%"></i></span>'+rateText(key+id,path)
 }
}
function meshDestination(r){
 const address=r.direct||r.alternate
 return address?address.replace(/:[0-9]+$/,'').replace(/^\[|\]$/g,''):r.serverRoute||r.name
}
function meshMap(hosts,rows,pick,r,s,direct,chosenDirect){
 const mobile=$('meshPaths').clientWidth<625
 const w=mobile?344:790,step=mobile?76:84,half=mobile?78:106
 const base=Math.max(mobile?244:270,hosts.length*step+24)
 const h=base+direct.length*44,mid=base/2,cx=w/2,left=cx-half,right=cx+half
 const start=mobile?30:64,end=w-start,port=mobile?19:25
 const ys=new Map(hosts.map((host,i)=>[host,mid+(i-(hosts.length-1)/2)*step]))
 const links=[],selected=[],pins=[],tracks=[]
 const focus=meshNodes(pick).at(-1)
 // Each relay owns one row. All curves meet the outer ports of the card.
 function leg(host,out){
  const y=ys.get(host)
  // Spread connections along each endpoint's rim, clear of its caption.
  const angle=(y-mid)/Math.max(step,(hosts.length-1)*step/2)*.86
  const anchor=out?end:start,sign=out?-1:1,edge=out?right:left
  const px=anchor+sign*port*Math.cos(angle),py=mid+port*Math.sin(angle)
  const run=Math.abs(edge-px)
  const near=(px+sign*run*.4)+' '+(py+(y-py)*.18)
  const far=(edge-sign*run*.36)+' '+y
  return out?'M'+edge+' '+y+' C'+far+' '+near+' '+px+' '+py
            :'M'+px+' '+py+' C'+near+' '+far+' '+edge+' '+y
 }
 function bridge(a,b){
  const y=ys.get(a),z=ys.get(b),side=y<z?1:-1,x=side===1?right:left
  const reach=x+side*Math.min(mobile?46:178,(mobile?12:36)+Math.abs(z-y)*(mobile ? .12 : .30))
  return 'M'+x+' '+(y+side*16)+' C'+reach+' '+(y+side*24)+' '+reach+' '+(z-side*24)+' '+x+' '+(z-side*16)
 }
 function wire(path,paths,chosen,failed=false,dim=false){
  const load=paths.reduce((n,p)=>n+(p.up||0)+(p.down||0),0)
  const busy=paths.some(p=>p.count)
  const style=busy?'used':failed?'loss':dim?'dim':''
  const width=(chosen?3:busy?2.4:1.6)+Math.min(3,Math.log1p(load/1024)*.34)
  const attrs=' style="stroke-width:'+width.toFixed(2)+'" d="'+path+'"'
  if(chosen)selected.push('<g class="wireSel '+style+'"><path'+attrs+'/></g>')
  else links.push('<path class="wire '+style+'"'+attrs+'/>')
 }
 function track(id,d,p){
  tracks.push('<g aria-hidden="true"><path class="motionTrack" fill="none" stroke="none" data-track="'+esc(r.listen+'|'+id)+'" data-up="'+(p.up||0)+'" data-down="'+(p.down||0)+'" d="'+d+'"/><circle class="dot-up" r="4.2"/><circle class="dot-down" r="4.2"/></g>')
 }
 function glyph(name,x,y,sz){
  return icon(name).replace('width="18" height="18"','x="'+(x-sz/2)+'" y="'+(y-sz/2)+'" width="'+sz+'" height="'+sz+'"')
 }
 function endpoint(x,name,label,caption,role){
  const target=role==='destination',limit=mobile?15:18
  const lines=Array.from(caption)
  const parts=[]
  while(lines.length&&parts.length<3)parts.push(lines.splice(0,limit).join(''))
  if(lines.length)parts[2]=parts[2].slice(0,-1)+'…'
  const text=parts.map((part,i)=>{
   const dx=mobile&&target?-17:0
   const fit=mobile&&target&&part.length>=13?' textLength="82" lengthAdjust="spacingAndGlyphs"':''
   return '<text class="subline" x="'+dx+'" y="'+(port+33+i*13)+'"'+fit+'>'+esc(part)+'</text>'
  }).join('')
  const title=target?(r.direct||r.alternate||caption):r.listen
  pins.push('<g transform="translate('+x+' '+mid+')" class="mapPin '+role+'"><title>'+esc(title)+'</title><circle class="disc" r="'+port+'"/>'+glyph(name,0,0,mobile?20:26)+'<text y="'+(port+18)+'">'+label+'</text>'+text+'</g>')
 }
 for(const [host,y] of ys){
  const check=s.checks?.[host],entry=host===pick?.host,exit=host===focus
  const incoming=rows.filter(p=>p.host===host),outgoing=rows.filter(p=>meshNodes(p).at(-1)===host)
  const failed=incoming.length?incoming.some(p=>p.status==='入口异常'):check?.error,external=!s.mesh.capabilities[host]
  if(incoming.length)wire(leg(host,false),incoming,entry,failed,!check?.at)
  if(outgoing.length)wire(leg(host,true),outgoing,exit,exit&&pick.bad,!outgoing.some(p=>p.ok))
  const role=external?'外部 TCP':entry?(exit?'单跳':'入口'):exit?'出口':failed?'入口异常':s.interfaces?.[host]||'中转'
  const caption=role+' · '+(exit&&!entry?'末段 '+meshMS(pick.x.targetMS):failed?'异常':meshMS(check?.ms))
  const chosen=meshNodes(pick).includes(host),cls='mapPin relayCard'+(chosen?' chosen':'')+(failed?' broken':'')
  const label=host.length>(mobile?15:20)?host.slice(0,mobile?13:18)+'…':host
  const gx=-half+(mobile?21:29),tx=mobile?17:21
  pins.push('<g class="'+cls+'" transform="translate('+cx+' '+y+')" data-point="'+esc(host)+'" tabindex="0" role="button" aria-label="'+esc(host+' '+caption)+'"><title>'+esc(host+' · '+(s.mesh.capabilities[host]||'外部 TCP'))+'</title><rect x="'+(-half)+'" y="-28" width="'+2*half+'" height="56" rx="16"/><circle class="disc" cx="'+gx+'" r="'+(mobile?14:18)+'"/>'+glyph('node',gx,0,mobile?17:21)+'<text x="'+tx+'" y="-3">'+esc(label)+'</text><text class="subline" x="'+tx+'" y="15">'+esc(caption)+'</text></g>')
 }
 for(const p of rows){
  const nodes=meshNodes(p)
  if(!nodes.every(h=>ys.has(h)))continue
  const via=nodes.slice(1).map((h,i)=>bridge(nodes[i],h)).join('')
  if(via)wire(via,[p],p===pick,p.bad,!p.ok)
  if(p.count||meshDots.has(r.listen+'|'+p.id+'up')||meshDots.has(r.listen+'|'+p.id+'down'))track(p.id,leg(p.host,false)+via+leg(nodes.at(-1),true),p)
 }
 // Each direct route has its own wide hit area, even without live traffic.
 direct.forEach((d,i)=>{
  const y=base+22+i*44,chosen=d===chosenDirect
  const side=mobile?6:12,inset=side+(direct.length-1-i)*(mobile?13:29)
  const path='M'+(start-port)+' '+mid+' Q'+inset+' '+y+' '+(cx-48)+' '+y+' H'+(cx+48)+' Q'+(w-inset)+' '+y+' '+(end+port)+' '+mid
  wire(path,[d.live||{count:d.count}],chosen,d.bad,!d.count&&!d.last?.at)
  if(d.live)track(d.label,path,d.live)
  pins.push('<g class="mapPin relayCardDirect'+(chosen?' chosen':'')+'" data-direct="'+d.label+'" role="button" tabindex="0" aria-pressed="'+chosen+'" aria-label="预览'+d.label+'">'+
   '<path class="directHit" d="'+path+'"/><rect x="'+(cx-39)+'" y="'+(y-14)+'" width="78" height="28" rx="14"/><text x="'+cx+'" y="'+(y+4)+'">'+d.label+'</text></g>')
 })
 endpoint(start,'devices','本机',r.listen.split(':').at(-1),'origin')
 endpoint(end,'groups','目标',meshDestination(r),'destination')
 const layout=esc(JSON.stringify([hosts,w,h]))
 return '<div class="netGraph"><svg class="routePlot" data-layout="'+layout+'" viewBox="0 0 '+w+' '+h+'" role="group" aria-label="中转拓扑，点选节点预览路径">'+'<g>'+links.join('')+'</g><g>'+selected.join('')+'</g><g>'+tracks.join('')+'</g><g>'+pins.join('')+'</g>'+'</svg></div>'+
 '<div class="netLegend"><span>选中</span><span>使用中</span><span>异常</span><span class="flowUp">上传</span><span class="flowDown">下载</span>'+(pick||chosenDirect?'<button data-cycle="-1" aria-label="上一条路径">‹</button><button data-cycle="1" aria-label="下一条路径">›</button>':'')+'</div>'
}
function meshObservations(p){
 const q=p.quality,x=p.x
 const parts=[]
 const source={cached:'节点缓存',retry:'节点复检',manual:'手动检测',auto:'自动检测',business:'业务建连'}
 const latest=p.status==='入口异常'&&p.probe?p.probe:x
 if(latest.at)parts.push((source[latest.source]||'路径记录')+' · '+clock(latest.at*1000))
 if(q?.samples){
  parts.push('聚合建连成功率 '+Math.round(q.ok*100/q.samples)+'%（'+q.ok+'/'+q.samples+'）')
  if(q.dialMS>0)parts.push('建连 '+meshMS(q.dialMS))
  parts.push('最近建连尝试 '+clock(q.lastDial*1000))
 }
 if(q?.fresh){
  parts.push('确认 RTT '+meshMS(q.rtt),'抖动 '+q.jitter.toFixed(1)+' ms',q.slow?'持续高延迟':'延迟正常')
 }
 return (parts.length?'<div class="netFoot">'+parts.map(v=>'<span>'+esc(v)+'</span>').join('')+'</div>':'')+(q?.error?'<p class="netProblem">聚合建连 · '+esc(q.error)+'</p>':'')
}
function pathBandwidth(p,empty){
 if(p.x.speedIncomplete)return p.speed?'上次 '+mb(p.speed):'测速未完成'
 return p.speed?mb(p.speed):empty
}
const meshHop=(name,addr,detail)=>'<div><small>'+name+'</small><b>'+esc(addr)+'</b><span>'+esc(detail)+'</span></div>'
function directDetail(p,r){
 const last=p.last
 const result=last?.at?(last.error?'失败':last.ms===0?'<1 ms':meshMS(last.ms)):'暂无记录'
 const protocol=(p.live?.protocols||[]).join('、')||({udp:'UDP',both:'TCP / UDP'}[r.protocol]||'TCP')
 const tcp=r.protocol!=='udp'
 return '<div class="netDetails">'+meshHop('本机',r.listen,protocol)+
  meshHop('目标 · '+p.label,p.address||'—',tcp?'最近 TCP 建连 '+result:'UDP 会话')+'</div>'+
  '<div class="netFoot">'+chip(p.status,p.count?'blue':'')+
  (last?.at?chip(last.error?'TCP 建连失败':'TCP 建连成功',last.error?'bad':'good')+'<span>业务建连 · '+esc(last.at)+'</span>':'')+
  (p.live?'<span>'+esc(meshRates(p.live))+'</span>':'')+'</div>'+
  (last?.error?'<p class="netProblem">'+esc(last.error)+'</p>':'<p hidden></p>')
}
function meshDetail(p,s,r){
 const x=p.x,check=s.checks?.[p.host],dst=r.direct||r.alternate||r.serverRoute||r.name
 const hop=meshHop
 if(p.external){
  const e=p.external,latency=check?.at&&!check.error?(check.ms===0?'<1 ms':meshMS(check.ms)):''
  const tcp=['TCP 握手',check?.at,latency||p.status].filter(Boolean).join(' · ')
  const sample=e.mbps&&e.at?[sampleMethod(e),mb(e.mbps),new Date(e.at*1000).toLocaleString(),e.age].filter(Boolean).join(' · '):''
  const peak=e.peak?'业务峰值 '+mb(e.peak)+' · 5 秒均值 · '+clock(e.peakAt*1000):''
  const details=[e.failed?'最近一次下载测速失败':'',sample,peak].filter(Boolean)
  return '<div class="netDetails">'+hop('本机',r.listen,tcp)+hop('外部 TCP',p.host,e.port?'端口 '+e.port:'固定转发')+
   hop('映射目标',dst,'外部转发，末段不可测')+'</div><div class="netFoot">'+
   chip(p.status,p.bad?'bad':latency?'good':'')+(p.count?chip(p.count+' 个连接','blue'):'')+
   details.map(v=>'<span>'+esc(v)+'</span>').join('')+'</div>'+(p.error?'<p class="netProblem">'+esc(p.error)+'</p>':'')
 }
 const health=['TCP','UDP','QUIC','DATAGRAM'].map(name=>{
  const sample=p.transports?.[name]
  const recent=sample&&Date.now()/1000-sample.at<300
  return chip(name+' '+(!sample?'未观测':!recent?'已过期':sample.ok?(name==='UDP'?'已回包':'可用'):'失败'),recent?(sample.ok?'good':'bad'):'')
 }).join('')
 const segmentInfo=selectedSegments(s.mesh,r,p).map(v=>v.label+' '+lossText(v.edge,0)+(v.edge.stale?'（已过期）':'')).join('　')
 const f=x.speedIncomplete&&x.speedFailure
 const speedNote=f?'最近测速'+f.reason+' · '+Math.floor(f.bytes/1024)+' / '+Math.ceil(f.expected/1024)+' KiB · '+f.ms+' ms':''
 const failure=x.at?'平滑失败率 '+Math.round(100*(x.failure||0))+'%'+(x.jitter?' · 延迟波动 '+meshMS(x.jitter):''):p.count?'实际连接已建立':'暂无检测记录'
 return '<div class="netDetails">'+hop('本机',r.listen,'管理通道 '+(check?.error?'异常':meshMS(check?.ms)))+
 hop('入口'+(p.protocols?.length?' · '+p.protocols.join('、'):''),p.host,(s.mesh.capabilities[p.host]||'外部 TCP')+(p.via?' · 节点间 '+meshMS(x.linkMS):''))+
 meshNodes(p).slice(1).map((h,i,a)=>hop(i===a.length-1?'出口 · TCP/TLS':'中继 · TCP/TLS',h+(!i&&x.peerPort?' · '+x.peerPort:''),i===a.length-1?'路径 '+pathBandwidth(p,'带宽未知'):'第 '+(i+2)+' 跳')).join('')+
 hop('目标',dst,'末段 '+meshMS(x.targetMS))+'</div><div class="netFoot">'+
 (speedNote?'<span>'+esc(speedNote)+'</span>':'')+(segmentInfo?'<span>'+esc('UDP 往返丢包 · '+segmentInfo)+'</span>':'')+health+chip(p.count&&!p.bad?'使用中':p.status,p.ok?'good':p.bad?'bad':'')+'<span>'+esc(failure)+'</span><span>'+esc(x.success?'最近成功 '+clock(x.success*1000):p.count?'':'暂无成功记录')+'</span>'+
 (p.count?chip(p.count+' 个连接','good'):'')+'</div>'+meshObservations(p)+(p.error?'<p class="netProblem">'+esc(p.error)+'</p>':'')
}
function drawPeerHealth(data){
 const rows=(data||[]).filter(v=>v.Attempts>0&&v.At*1000>Date.now()-300000)
 $('peerHealth').hidden=!rows.length
 patchHTML($('peerHealthRows'),rows.map(v=>{
  const status=v.Failures?'连续失败 '+Number(v.Failures)+' 次':meshMS(v.MS)
  const jitter=v.Success>1?' · 抖动 '+meshMS(v.Jitter):''
  return '<div><b>'+esc(v.From)+' → '+esc(v.To)+'</b><span>'+esc(status+jitter)+'</span><span>成功 '+Number(v.Success)+' / '+Number(v.Attempts)+' · '+clock(v.At*1000)+'</span></div>'
 }).join(''))
}
// Only sample the visible mapping. Leave gaps when the window was hidden.
let pathHistory
function pathTrends(s,key,traffic,at){
 if(!pathHistory||pathHistory.key!==key||pathHistory.pid!==s.pid||at<pathHistory.last)
  pathHistory={key,pid:s.pid,last:-Infinity,paths:new Map()}
 const h=pathHistory
 if(at-h.last<1900)return
 h.last=at
 const active=new Map([...traffic.byPath,...traffic.direct])
 for(const [id,data] of h.paths){
  while(data.length&&data[0].t<at-60000)data.shift()
  if(!data.length||(!active.has(id)&&!data.some(p=>p.up||p.down)))h.paths.delete(id)
  else if(!active.has(id))data.push({t:at,up:0,down:0})
 }
 for(const [id,v] of active){
  const data=h.paths.get(id)||[]
  if(!data.length&&h.paths.size>=128)continue
  data.push({t:at,up:v.up*8e-6,down:v.down*8e-6})
  h.paths.set(id,data)
 }
}
function pathTrend(id,title){
 const a=pathHistory?.paths.get(id)
 if(!a?.length)return ''
 return '<div class="pathTrend"><b>'+esc(title)+'</b><span>↑ 上传　↓ 下载</span>'+trafficTrend(a)+'</div>'
}
function directPaths(r,t,traffic){
 return [['直连',r.direct],['备用直连',r.alternate]].flatMap(([label,address])=>{
  const live=traffic.direct.get(label),count=live?.count||t.active?.[label]||0
  if(!address&&!count)return []
  const last=r.protocol!=='udp'&&t.attempts?.[label+' '+address]
  const disabled=t.policy.direct==='relay'
  const status=count?count+' 连接':disabled?'仅中转':t.retry>0?'冷却 '+t.retry+' 秒':'空闲'
  const bad=!!last?.error&&!disabled
  return [{label,address,count,live,status,last,bad}]
 })
}
function directTable(paths,selected){
 if(!paths.length)return ''
 const labels=['路径','目标地址','最近 TCP 建连','实时速率','状态']
 const rows=paths.map(({label,address,count,live,status,last,bad})=>{
  const timing=last?.at?last.at+' · '+(last.error?'失败':last.ms===0?'<1 ms':meshMS(last.ms)):'暂无记录'
  const fields=[label,address||'—',timing]
  const rates=live?'<span>↓ '+esc(size(live.down||0))+'/s</span><span>↑ '+esc(size(live.up||0))+'/s</span>':'—'
  return '<button class="netRow" data-net-id="'+esc(label)+'" aria-pressed="'+(selected?.label===label)+'">'+fields.map((v,i)=>'<span data-label="'+labels[i]+'">'+esc(v)+(i===2&&last?.error?'<small>'+esc(last.error)+'</small>':'')+'</span>').join('')+'<span class="directRates" data-label="实时速率">'+rates+'</span>'+chip(status,count?'blue':bad?'bad':'')+'</button>'
 }).join('')
 return '<section class="netTable directPaths"><div class="netRow netLabels">'+labels.map(l=>'<span>'+l+'</span>').join('')+'</div>'+rows+'</section>'
}
function drawMesh(s){
 drawPeerHealth(s.mesh?.peerHealth)
 const select=$('meshRoute'),old=resumePage?.key||select.value
 patchHTML(select,s.config.routes.map(r=>'<option value="'+esc(r.listen)+'">'+esc(r.name)+'</option>').join(''))
 if([...select.options].some(o=>o.value===old))select.value=old
 const key=select.value,t=s.rows[key],r=s.config.routes.find(r=>r.listen===key)
 if(meshKey!==key){meshKey=key;meshPick='';meshFilter='all';meshNote='';meshErrors={};meshCache=''}
 if(resumePage?.key===key&&s.mesh){
  meshFilter=resumePage.filter;meshPick=resumePage.pick;$('meshSort').value=resumePage.sort
 }
 const hosts=[...new Set((s.config.relays||[]).map(n=>n.host).filter(h=>Object.hasOwn(s.mesh?.capabilities||{},h)))]
 const traffic=meshTraffic(s,key)
 const managed=hosts.length
 for(const n of s.config.relays||[])if(r?.protocol!=='udp'&&n.type==='tcp'&&!n.disabled&&(!n.route||n.route===r?.name)&&!hosts.includes(n.host))hosts.push(n.host)
 const enabled=t&&r&&r.protocol!=='udp'&&!r.disabled&&t.policy.mesh==='adaptive'&&t.policy.direct!=='only'
 $('meshTest').disabled=!enabled||meshBusy||s.mesh?.probing||!managed
 $('meshTest').textContent=meshBusy||s.mesh?.probing?'检测中…':'检测路径'
 select.disabled=meshBusy
 $('meshNotice').textContent=r?.protocol==='udp'?'UDP 映射仅展示实际会话，不进行 TCP 目标探测。':r?.protocol==='both'?'路径检测仅验证 TCP，UDP 回包请在实时连接中查看。':meshNote
 const empty= !r?'暂无端口映射':r.disabled?'此映射已停用':!s.mesh?'正在获取拓扑…':''
 if(empty){$('segmentPanel').hidden=true;stopMesh();meshCache='';patchHTML($('meshPaths'),'<section class="netEmpty">'+empty+'</section>');return}
 const rows=meshRows(s,key,hosts,t.active,Date.now()/1000,traffic)
 const directRows=directPaths(r,t,traffic)
 const sort=$('meshSort').value
 const readout=updateMeshReadout(key,s.sampleAt??Date.now(),t,traffic)
 pathTrends(s,key,traffic,s.sampleAt??Date.now())
 const directHistory=directSamples(s.mesh,key,directRows)
 const signature=JSON.stringify([directHistory,directRows,pathHistory.last,traffic.change,s.mesh.links?.at,s.mesh.linksFresh,readout,$('meshPaths').clientWidth<625,key,r,rows,t.upRate,t.downRate,traffic.count,[...traffic.direct],s.mesh.interval,s.mesh.probing,s.mesh.capabilities,s.mesh.diagnostics,s.mesh.history,t.candidates,t.spill,t.preference,t.selectionReason,t.large,t.retry,t.preferredHost,t.policy,s.checks,s.interfaces,meshPick,meshFilter,sort])
 if(meshCache===signature)return
 const filters={all:'全部',live:'使用中',direct:'直连',single:'单跳',dual:'多跳',error:'异常'}
 const matches=(p,f)=>f!=='direct'&&(f==='all'||(f==='live'?p.count>0:f==='single'?!p.via:f==='dual'?!!p.via:p.bad||p.status==='已过期'))
 const directMatches=(p,f)=>f==='all'||f==='direct'||(f==='live'&&p.count>0)||(f==='error'&&p.bad)
 const shownDirect=directRows.filter(p=>directMatches(p,meshFilter))
 const list=rows.filter(p=>matches(p,meshFilter))
 const rank=p=>meshFilter==='error'?(p.bad?0:1):p.count?-1-(p.down||0)-(p.up||0):p.ok?1:p.bad?3:2
 list.sort((a,b)=>sort==='speed'?b.speed-a.speed:sort==='delay'?((a.ok&&a.x.ms)||Infinity)-((b.ok&&b.x.ms)||Infinity):hosts.indexOf(a.host)-hosts.indexOf(b.host)||Number(!!a.via)-Number(!!b.via)||hosts.indexOf(a.via)-hosts.indexOf(b.via))
 const relayPick=list.find(p=>p.id===meshPick)||list.slice().sort((a,b)=>rank(a)-rank(b))[0]
 const chosenDirect=shownDirect.find(d=>d.label===meshPick)||(!relayPick||(!relayPick.count&&relayPick.id!==meshPick&&meshFilter!=='error')?shownDirect.find(d=>d.count)||(!relayPick&&shownDirect[0]):null)
 const pick=chosenDirect?null:relayPick
 drawSegments(s.mesh,r,pick)
 const ready=rows.filter(p=>p.ok).length,measured=rows.filter(p=>!p.external&&(p.ok||p.bad)).length
 const expired=rows.filter(p=>p.status==='已过期').length
 const summary=!hosts.length?(directRows.length?'无中转节点':'暂无可用节点'):!managed?'仅外部 TCP · 检测节点可测握手':expired&&!ready?'过期 '+expired+' 条':measured?ready+' / '+measured+' 可达':'尚未检测'
 const active=s.mesh.flows?traffic.count:Object.values(t.active||{}).reduce((a,b)=>a+b,0)
 const title=chosenDirect?(chosenDirect.count?'使用中':'预览')+' · '+chosenDirect.label:pick?(pick.count?'使用中':'预览')+' · '+(pick.via?'多跳':pick.bond?'聚合':s.mesh.capabilities[pick.host]?'单跳':'外部 TCP'):'路径概览'
 const heading='<div class="row netHeading"><h3>'+title+'</h3><div class="tools">'+chip('映射 · '+active+' 个连接',active?'blue':'')+rateText(key,{up:t.upRate,down:t.downRate},'chip blue')+'</div></div>'
 const share=meshShares(key,traffic)
 const live=list.filter(p=>p.count).map(p=>{
  const type=p.bond?'聚合':p.via?'多跳':s.mesh.capabilities[p.host]?'单跳':'外部 TCP'
  const stage=p.bulk&&p.small?'混合':p.bulk?'大流量':p.small?'小流量':p.up||p.down?'传输中':'已连接'
  const mode=esc([type,...(p.protocols||[]),stage].join(' · '))
  return '<button data-net-live="'+esc(p.id)+'" aria-pressed="'+(p===pick)+'"><span>'+mode+' · '+p.count+' 条</span>'+share(p.id,p,[r.listen,p.host,p.via,r.direct||r.alternate||r.serverRoute||r.name].filter(Boolean).join(' → '))+'</button>'
 })
 if(['all','live','direct'].includes(meshFilter))for(const [label,v] of traffic.direct){
  live.push('<button data-net-live="'+esc(label)+'" aria-pressed="'+(chosenDirect?.label===label)+'"><span>'+esc([label,...(v.protocols||[])].join(' · '))+' · '+v.count+' 条</span>'+share(label,v,r.listen+' → '+(label==='备用直连'?r.alternate:r.direct))+'</button>')
 }
 const change=traffic.change&&['all','live'].includes(meshFilter)?'<div class="laneChange">本映射最近调度 · '+esc(new Date(traffic.change.at).toLocaleTimeString())+' · '+esc(traffic.change.reason)+'</div>':'<div class="laneChange" hidden></div>'
 const panel=live.length?'<div class="netLive">'+live.join('')+'</div>':'<div class="netLive" hidden></div>'
 const visible=meshFilter==='all'?hosts:hosts.filter(h=>list.some(p=>meshNodes(p).includes(h)))
 const mapped=chosenDirect?{...r,direct:chosenDirect.address}:r
 const diagram=pick||chosenDirect?meshMap(visible,list,pick,mapped,s,shownDirect,chosenDirect)+(pick?meshDetail(pick,s,r):directDetail(chosenDirect,r)):'<p class="netEmpty">'+(meshFilter==='live'?'当前没有使用中的路径':'当前分类暂无路径')+'</p>'
 const trends=pick?pathTrend(pick.id,[pick.host,pick.via].filter(Boolean).join(' → ')):chosenDirect?pathTrend(chosenDirect.label,chosenDirect.label):''
 const toolbar=Object.keys(filters).map(f=>'<button data-net-filter="'+f+'" aria-pressed="'+(f===meshFilter)+'">'+filters[f]+' '+(rows.filter(p=>matches(p,f)).length+directRows.filter(p=>directMatches(p,f)).length)+'</button>').join('')
 const labels=['入口','出口','路径耗时','节点间带宽','状态']
 const table=list.map(p=>{
  const status=p.count?p.count+' 连接':p.status
  const cell=(label,text)=>'<span data-label="'+label+'">'+esc(text)+'</span>'
  return '<button class="netRow" data-net-id="'+esc(p.id)+'" aria-pressed="'+(p.id===pick?.id)+'">'+cell('入口',p.host)+cell('出口',p.external?'外部 TCP':p.via||'单跳')+cell('路径耗时',p.error?'—':meshMS(p.x.ms))+cell('节点间带宽',pathBandwidth(p,'—'))+chip(status,p.count?'blue':p.ok?'good':p.bad?'bad':'')+'</button>'
 }).join('')
 patchHTML($('meshPaths'),'<section class="netOverview"><div class="netTabs">'+toolbar+'</div>'+heading+panel+change+diagram+directTable(shownDirect,chosenDirect)+'<div class="trendSlot">'+trends+'</div>'+qualitySummary(pick,t,s,chosenDirect,directHistory,r)+'</section><div class="netFoot">'+chip(summary,ready?'good':'')+'<span>'+(s.mesh.interval==null?'路径检测':s.mesh.interval?'低负载时每 '+Number(s.mesh.interval)+' 分钟轮检一个映射':'自动检测已关闭')+'</span></div>'+
 (table?'<section class="netTable"><div class="netRow netLabels">'+labels.map(l=>'<span>'+l+'</span>').join('')+'</div>'+table+'</section>':'')+
 '<p class="netHint">占比按本映射全部活跃路径的上下行合计速率计算，每 2 秒更新。聚合连接分路径展示。「检测路径」手动测试候选线路，结果参与后续选路。点选节点仅预览。路径耗时不含本机到入口。外部 TCP 握手不计入路径可达率。'+(expired?' '+expired+' 条记录已过期，可重新检测。':!measured&&enabled&&managed?' 点击「检测路径」获取实测数据。':'')+'</p>')
 meshCache=signature
 animateMesh()
}
function selectMapItem(e){
 const b=e.target.closest('button,[data-point],[data-direct]')
 if(!b||!state?.mesh)return
 const {netFilter,netId,point,cycle}=b.dataset
 if(netFilter){meshFilter=netFilter;meshPick=''}
 if(netId||b.dataset.netLive||b.dataset.direct)meshPick=netId||b.dataset.netLive||b.dataset.direct
 if(cycle||point){
  const items=[...$('meshPaths').querySelectorAll('[data-net-id]')]
  const current=items.findIndex(el=>el.getAttribute('aria-pressed')==='true')
  if(cycle&&items.length)meshPick=items[(current+Number(cycle)+items.length)%items.length].dataset.netId
  if(point){
   const key=$('meshRoute').value
   const paths=meshRows(state,key,[...new Set(items.filter(el=>el.dataset.netId.includes('|')).map(el=>el.dataset.netId.split('|')[0]))],state.rows[key].active,Date.now()/1000)
   const choices=paths.filter(p=>(meshNodes(p).includes(point))&&items.some(el=>el.dataset.netId===p.id))
   const weight=p=>p.count?0:p.ok?1:p.bad?3:2
   choices.sort((a,b)=>weight(a)-weight(b)||Number(b.host===point)-Number(a.host===point))
   const currentID=items[current]?.dataset.netId
   const pos=choices.findIndex(p=>p.id===currentID)
   if(choices.length){meshPick=choices[(pos+1)%choices.length].id}
  }
 }
 drawMesh(state)
 if(netId&&$('meshPaths').getBoundingClientRect().top<0)$('meshPaths').scrollIntoView({block:'start',behavior:matchMedia('(prefers-reduced-motion: reduce)').matches?'auto':'smooth'})
}
$('meshPaths').onclick=selectMapItem
$('meshPaths').onkeydown=e=>{
 if(e.target.closest('[data-point],[data-direct]')&&(e.key==='Enter'||e.key===' ')){e.preventDefault();selectMapItem(e)}
}
if(window.ResizeObserver)new ResizeObserver(()=>{if(view==='topology'&&state?.mesh)drawMesh(state)}).observe($('meshPaths'))
$('meshSort').onchange=()=>drawMesh(state)
$('meshRoute').onchange=()=>{meshNote='';meshErrors={};drawMesh(state)}
$('meshTest').onclick=async()=>{
 if(meshBusy)return
 const key=$('meshRoute').value
 meshBusy=true;meshNote='正在检测入口、出口和目标…';meshErrors={};drawMesh(state)
 try{
 const resp=await fetch('/api/topology?listen='+encodeURIComponent(key),{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:'{}',signal:AbortSignal.timeout(21000)})
 if(!resp.ok)throw Error(await resp.text())
 const rows=(await resp.json())||[]
 if(key!==$('meshRoute').value)return
 if(state.mesh?.paths){
  const snapshot=state.mesh.paths[key]||{}
  for(const row of rows)if(!row.error&&row.paths)snapshot[row.entry]=row.paths
  state.mesh.paths[key]=snapshot
 }
 let ok=0,total=0,incomplete=0
 for(const r of rows){if(r.error)meshErrors[r.entry]=r.error;for(const p of r.paths||[]){total++;if(!p.error){ok++;if(p.speedIncomplete)incomplete++}}}
 const failed=Object.keys(meshErrors).length
 meshNote=clock(Date.now())+' · '+(total?ok+' / '+total+' 条路径可达':'未返回路径')+(incomplete?' · '+incomplete+' 条测速未完成':'')+(failed?' · '+failed+' 个入口检测失败':'')
 }catch(e){meshNote=e.message}
 finally{meshBusy=false;drawMesh(state)}
}

let syncInfo=null,syncWorking=false,inviteTimer,invitePending
const syncButton=(action,label,attrs='')=>'<button data-sync="'+action+'" '+attrs+'>'+label+'</button>'
function configPreview(c){
 if(!c)return ''
 return '<details class="syncPreview"><summary>查看待应用配置 · '+c.routes.length+' 组映射 · '+(c.relays?.length||0)+' 个节点</summary><pre>'+esc(JSON.stringify(c,null,2))+'</pre></details>'
}
function deviceDetails(d){
 const os={darwin:'macOS',android:'Android',windows:'Windows',linux:'Linux',ios:'iOS'}
 const platform=d.OS||d.BuildLabel?.split('-')[0]
 const core=d.CoreVersion||d.BuildLabel?.split(' ')[1]
 return '<span class="deviceMeta">'+esc(os[platform]||platform||'系统未知')+'</span>'+
  '<span class="deviceVersions"><span>运行中应用 <b>'+esc(d.AppVersion||'未上报')+'</b></span>'+
  '<span>转发核心 <b>'+esc(core||'未上报')+'</b></span>'+
  '<span>管理页面 <b>'+esc(d.WebVersion||'未上报')+'</b></span>'+
  '<span>调度策略 <b>'+esc(d.RulesVersion?'v'+d.RulesVersion:'未上报')+'</b></span></span>'
}
function deviceDate(at){return at?new Date(at*1000).toLocaleString():'未上报'}
function drawDevices(d){
 if(syncWorking)return
 const key=JSON.stringify([d,state.config.relays?.map(n=>n.host),Math.floor(Date.now()/10000)])
 if(syncInfo?.key===key)return
 syncInfo={...d,key}
 const admin=d.Owner,paired=d.Enabled&&!d.Pending
 drawPermissions(d,paired,admin)
 if(paired&&$('updates').hidden){setTimeout(()=>refreshWeb(),500);scheduleRelease()}
 $('updates').hidden=!paired
 $('autoCoreRow').hidden=!d.SupportsAutoCore
 $('autoCoreToggle').setAttribute('aria-checked',String(!!d.AutoCore))
 $('autoCoreToggle').textContent=d.AutoCore?'已开启':'已关闭'
 $('autoCoreStatus').textContent=d.AutoCore?(d.AutoCoreStatus||'等待空闲，运行虚拟局域网时暂缓更新'):'仅手动切换核心'
 $('joinBox').hidden=d.Enabled
 $('scanPair').hidden=!location.search.includes('android')
 if(!$('deviceName').value)$('deviceName').value=d.Name||''
 const nodes=(state.config.relays||[]).filter(n=>n.control&&!n.disabled)
 $('newCenter').hidden=!nodes.length
 patchHTML($('syncHost'),nodes.map(n=>'<option>'+esc(n.host)+'</option>').join(''))
 const title=d.Pending?'等待确认':!d.Enabled?'尚未配对':d.LocalOnly?'仅本机配置':d.Conflict?'版本冲突':d.Offline?'离线或副本模式':'同步已启用'
 const role=admin?'管理设备':d.Writer?'双向同步':'只读'
 patchHTML($('syncHead'),'<div class="row"><h3>'+esc(d.Name)+'</h3>'+chip(title,d.Offline||d.Conflict?'bad':paired?'good':'')+'</div>'+
 (d.SupportsDeviceNames?deviceDetails(d)+(paired?'<p>最近同步 · '+deviceDate(d.Last)+'</p>':''):'')+
 (d.Enabled?'<p>'+esc(d.Hub)+' · '+(d.Pending?'申请中':role+' · 本机 v'+d.Version+' / 共享 v'+d.Remote)+'</p>':'')+
 (d.ID?'<p>本机指纹 · <code>'+esc(d.ID.slice(0,16))+'</code></p>':'')+
 (d.Replicas?.length?'<p>只读副本 · '+esc(d.Replicas.join(' · '))+'</p>':'')+
 '<p>'+esc(d.Message||'请在管理设备上生成一次性配对码')+'</p>')
 const configOps=d.LocalOnly?syncButton('resumeSync','恢复同步',d.Remote?'':'disabled'):
  syncButton('pull','立即同步')+(d.SupportsLocalOnly&&d.Version?syncButton('localOnly','仅本机配置'):'')
 patchHTML($('syncOps'),(paired?configOps+(d.SupportsDeviceNames?syncButton('rename','修改本机名称'):''):'')+(admin&&!d.LocalOnly&&!d.Offline&&!d.Conflict?(d.SupportsBackupRefresh?syncButton('refreshBackups','同步备用端口'):'')+syncButton('refreshNodes','更新节点名单'):'')+(admin?syncButton('invite','添加新设备 · 显示二维码','class="primary"'):'')+(d.Pending?syncButton('cancel','取消本机等待'):''))
 let html=''
 if(d.Conflict)html+='<section><h3>选择保留的版本</h3>'+configPreview(d.Preview)+'<div class="tools">'+syncButton('download','使用共享版本')+(d.Writer?syncButton('push','发布本机版本'):'')+'</div></section>'
 const devices=(d.Devices||[]).sort((a,b)=>Number(b.Pending)-Number(a.Pending)||a.ID.localeCompare(b.ID))
 if(invitePending&&(!admin||devices.some(x=>x.Pending&&!invitePending.has(x.ID+':'+x.Until)))){
  hideInvitation()
  if(admin)$('syncFeedback').textContent='已收到新申请，请在「设备与申请」中核对该申请的指纹与手机的「本机指纹」，一致后再批准。'
 }
 if(admin){
 html+='<section><h3>设备与申请</h3>'+(devices.map(x=>{
 const seen=d.LastSeen?.[x.ID]
 const status=x.Pending?(x.Proposal?'申请上传并发布':'申请下载'):(x.Writer?'双向同步':'只读')
 const args='data-id="'+esc(x.ID)+'"'
 const online=!seen||d.Offline?'状态未知':Date.now()/1000-seen<120?'在线':'离线'
 const alias=x.Alias?'<p>设备名称 · '+esc(x.Name)+'</p>':''
 const details=deviceDetails(x)+'<p>最近在线 · '+deviceDate(seen)+'<br>最近同步 · '+deviceDate(x.LastSync)+'</p>'
 const permission=d.SupportsSetWriter&&!d.Offline&&!x.Pending?syncButton('setWriter',x.Writer?'改为只读':'改为双向同步',args+(x.Writer?'':' data-writer="1"')):''
 const edit=d.SupportsDeviceNames&&!x.Pending?syncButton('alias',x.Alias?'修改备注':'设置备注',args):''
 return '<div class="deviceLine"><div class="row"><b>'+esc(x.Alias||x.Name||x.OS)+'</b><div class="deviceBadges">'+(!x.Pending?chip(online,online==='在线'?'good':''):'')+chip(status,x.Pending?'blue':'good')+'</div></div>'+alias+details+'<p>指纹 · <code>'+esc(x.ID.slice(0,16))+'</code></p>'+configPreview(x.Proposal)+'<div class="tools">'+edit+permission+(!x.Pending?syncButton('remoteView','运行状态',args):'')+(x.Pending?syncButton('approve','批准 · 后续只读',args)+syncButton('approve','批准 · 双向同步',args+' data-writer="1"'):'')+syncButton('revoke',x.Pending?'拒绝':'撤销授权',args+' class="remove"')+'</div></div>'
 }).join('')||'<p>暂无其他设备</p>')+'</section>'
 html+='<section><h3>共享版本</h3>'+(d.History||[]).map(v=>'<div class="row deviceLine"><span>v'+v.Version+' · '+esc(v.Author)+'<p>'+esc(new Date(v.At*1000).toLocaleString())+'</p></span>'+(v.Version===d.Remote?chip('当前版本','good'):syncButton('rollback','恢复','data-version="'+v.Version+'"'))+'</div>').join('')+'</section>'
 }
 patchHTML($('syncRecords'),html)
}
function hideInvitation(){
 clearInterval(inviteTimer);invitePending=null;$('inviteBox').hidden=true;$('inviteQR').removeAttribute('src');$('inviteText').value=''
}
function showInvitation(result,devices,expires){
 hideInvitation()
 invitePending=new Set(devices.filter(x=>x.Pending).map(x=>x.ID+':'+x.Until))
 $('inviteQR').src='data:image/png;base64,'+result.qr
 $('inviteText').value=result.code
 $('inviteBox').querySelector('details').open=false
 $('inviteBox').hidden=false
 const tick=()=>{
  const left=Math.ceil((expires-Date.now())/1000)
  if(left<=0){hideInvitation();$('syncFeedback').textContent='配对码已过期，请重新添加新设备。';return}
  $('inviteTime').textContent=Math.floor(left/60)+':'+String(left%60).padStart(2,'0')
 }
 inviteTimer=setInterval(tick,1000)
 tick()
 $('inviteBox').scrollIntoView({block:'nearest'})
}
$('hideInvite').onclick=hideInvitation
$('scanPair').onclick=()=>location.href='portrelay://scan'
window.receivePairCode=code=>{
 if($('joinBox').hidden||!/^PR1\.[A-Za-z0-9_-]+$/.test(code))return
 $('pairToken').value=code
 $('scanStatus').textContent='已扫描，请确认同步方向后点击「申请配对」。'
 $('joinBox').scrollIntoView({block:'nearest'})
}
$('pairToken').oninput=()=>{$('scanStatus').textContent=''}
function editName(action,id){
 const alias=action==='alias',editor=$('deviceEditor'),input=$('deviceInput')
 const device=alias?syncInfo.Devices.find(x=>x.ID===id):syncInfo
 if(!device)return
 editor.dataset.action=action;editor.dataset.id=id||''
 $('deviceEditorTitle').textContent=alias?'设备备注':'修改本机名称'
 $('deviceHint').textContent=alias?device.Name+' · 仅管理端显示，留空清除备注':'最多 40 个字符，改名不影响设备授权'
 $('deviceError').textContent=''
 $('defaultName').hidden=alias
 input.required=!alias;input.value=alias?device.Alias||'':device.Name
 editor.showModal();input.select()
}
$('defaultName').onclick=()=>{$('deviceInput').value=syncInfo.SystemName||''}
$('cancelName').onclick=()=>$('deviceEditor').close()
$('deviceEditor').oncancel=e=>{if(syncWorking)e.preventDefault()}
$('deviceForm').onsubmit=async e=>{
 e.preventDefault()
 if(syncWorking)return
 const editor=$('deviceEditor'),{action,id}=editor.dataset,name=$('deviceInput').value.trim()
 if(action==='rename'&&!name){$('deviceError').textContent='请输入设备名称';return}
 syncWorking=true;$('saveName').disabled=$('cancelName').disabled=true
 try{
  const resp=await fetch('/api/sync',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:JSON.stringify({Action:action,ID:id,Name:name})})
  if(!resp.ok)throw Error(await resp.text())
  editor.close()
  $('syncFeedback').textContent=action==='rename'?'本机名称已保存':name?'设备备注已保存':'设备备注已清除'
 }catch(err){$('deviceError').textContent=err.message}
 finally{syncWorking=false;$('saveName').disabled=$('cancelName').disabled=false;syncInfo=null}
 const resp=await fetch('/api/sync')
 if(resp.ok)drawDevices(await resp.json())
}
$('devices').onclick=async e=>{
 const b=e.target.closest('button[data-sync]')
 if(!b||syncWorking)return
 const {sync:action,id,version,writer}=b.dataset
 if(action==='remoteView'){showRemote(id);return}
 if(action==='rename'||action==='alias'){editName(action,id);return}
 const x={Action:action,ID:id,Writer:!!writer,Version:Number(version||0),Base:syncInfo?.Remote||0}
 if(action==='autoCore')x.Allow=!syncInfo?.AutoCore
 if(action==='join'||action==='setup')x.Name=$('deviceName').value
 if(action==='setup')x.Host=$('syncHost').value
 if(action==='join'){x.Code=$('pairToken').value.trim();x.Direction=$('pairDirection').value}
 const pending=syncInfo?.Devices||[],expires=Date.now()+300000
 const proposal=syncInfo?.Devices?.find(d=>d.ID===id)?.Proposal
 const warnings={approve:'请核对两端显示的指纹。'+(proposal?'批准后将用该设备提交的配置替换共享配置并同步到其他设备。':'')+(writer?'允许此设备后续自动发布配置。':'后续只允许此设备下载配置。'),revoke:'拒绝或撤销此设备的后续访问？已建立的业务连接不会被切断。',setup:'将本机配置发布到所选节点，并将其他托管节点设为只读副本？',push:'使用本机版本覆盖当前共享配置？',download:'用共享配置替换本机的未发布更改？',rollback:'恢复为 v'+version+' 并发布为新版本？'}
 warnings.localOnly='开启后，本机保存的映射、节点和策略不再上传，也不会被共享配置覆盖。重启后继续生效。确定开启？'
 warnings.resumeSync='恢复同步将使用共享版本 v'+x.Base+' 替换本机的映射、节点和策略。本机不同的配置会先备份，不会上传。确定恢复？'
 if(action==='setWriter'){
  const device=pending.find(d=>d.ID===id)
  if(!device||device.Pending)return
  warnings.setWriter='将「'+(device.Alias||device.Name||device.OS)+'」改为'+(writer?'双向同步？该设备可以发布配置给整个设备组。':'只读？该设备仍可下载共享配置，但不能再发布。')
 }
 if(warnings[action]&&!confirm(warnings[action]))return
 syncWorking=true;$('syncFeedback').textContent='处理中…';b.disabled=true
 try{
 if(action==='refreshBackups'){
  const plan=await remoteAPI({Action:'previewBackups',Base:x.Base})
  if(!plan.preview){$('syncFeedback').textContent='已登记节点的备用端口已同步';return}
  if(!confirm('仅同步已登记节点的备用控制端口，保留现有成员和主端口。副本将在连接主节点后同步。\n\n'+plan.preview)){$('syncFeedback').textContent='已取消，未修改';return}
  x.Code=plan.code
 }
 if(action==='refreshNodes'){
  const plan=await remoteAPI({Action:'previewNodes',Base:x.Base})
  if(!confirm('将按已同步的配置更新名单。只读副本可读取共享配置和设备名单，并参与节点间检测。移除副本不会删除已保存的副本数据。\n\n'+plan.preview)){$('syncFeedback').textContent='已取消，未修改';return}
  x.Code=plan.code
 }
 const resp=await fetch('/api/sync',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:JSON.stringify(x)})
 if(!resp.ok)throw Error(await resp.text())
 const result=await resp.json()
 if(result?.qr)showInvitation(result,pending,expires)
 if(action==='join'){$('pairToken').value='';$('scanStatus').textContent=''}
 if(action==='setWriter'){$('syncFeedback').textContent=writer?'已改为双向同步':'已改为只读';return}
 $('syncFeedback').textContent=action==='refreshBackups'?'已更新配置中心的备用端口，副本将在连接后同步':''
 }catch(err){$('syncFeedback').textContent=err.message}
 finally{b.disabled=false;syncWorking=false;syncInfo=null;const r=await fetch('/api/sync');if(r.ok)drawDevices(await r.json())}
}

// The signed update endpoint is also used by older installed cores.
const releaseNotice=$('releaseNotice'),releaseInterval=6*60*60*1000
let releaseTimer,releaseBusy=false,releaseDue=0,releaseSerial=0,noticeVersions=[],noticeInfo
const skippedHere=new Set()
function versionSkipped(version){
 const key='portrelay.skip.'+encodeURIComponent(version)
 if(skippedHere.has(key))return true
 try{if(localStorage.getItem(key)==='1')return true}catch{}
 try{return document.cookie.split(';').some(v=>v.trim()===key+'=1')}catch{return false}
}
function skipVersion(version){
 const key='portrelay.skip.'+encodeURIComponent(version)
 skippedHere.add(key)
 try{localStorage.setItem(key,'1');return}catch{}
 // Android WebViews with DOM storage disabled can still persist cookies.
 try{document.cookie=key+'=1; Max-Age=31536000; Path=/; SameSite=Strict'}catch{}
}
function releaseRequest(download=false,signal){
 return fetch('/api/sync',{method:'POST',signal,headers:{'X-PortRelay':'save','Content-Type':'application/json'},body:JSON.stringify({Action:download?'getUpdate':'checkUpdate'})})
}
function packageVersion(d){
 return d.available&&(d.newVersion||/^可更新到\s+(\S+)/.exec(d.status||'')?.[1])
}
// Minimum native shell for each desktop platform. Raise only for required
// shell changes. Older cores return platform and shell together in local.
const shellMinimum=/*NATIVE_MINIMUM*/{}
function olderVersion(a,b){
 if(!/^\d+\.\d+\.\d+$/.test(a)||!/^\d+\.\d+\.\d+$/.test(b))return false
 const right=b.split('.').map(Number)
 for(const [i,n] of a.split('.').map(Number).entries())if(n!==right[i])return n<right[i]
 return false
}
function needsInstall(d){
 const target=packageVersion(d)
 if(!target)return false
 if(d.installRequired!=null)return d.installRequired===true||d.installRequired==='yes'
 const [platform,shell]=(d.local||'').split(' ')
 if(shell===target||olderVersion(target,shell))return false
 const os=platform.split('-')[0]
 if(os==='android')return !d.newCore&&d.core!==target
 const minimum=shellMinimum[platform]||(['darwin','windows'].includes(os)?'1.1.0':'')
 if(!minimum)return false
 return olderVersion(shell,minimum)&&!olderVersion(target,minimum)
}
function offerRelease(d){
 const app=packageVersion(d)
 if(!needsInstall(d)||versionSkipped(app))return
 noticeInfo=d
 noticeVersions=[app]
 $('noticeTitle').textContent='发现新版本 '+app
 $('noticeText').textContent='此版本需要安装应用才能完成更新。'
 releaseNotice.showModal()
}
function releaseBlocked(){
 return dirty||busy||syncWorking||webChecking||webPending||$('checkRelease').disabled||document.querySelector('dialog[open]')||!$('inviteBox').hidden||$('pairToken').value||document.activeElement.matches('input,textarea,select')
}
function scheduleRelease(){
 clearTimeout(releaseTimer)
 if(!suspended()&&!new URLSearchParams(location.search).has('builtin')){
  releaseTimer=setTimeout(autoRelease,Math.max(1800,releaseDue-Date.now()))
 }
}
async function autoRelease(){
 if(suspended()||releaseBusy)return
 if(releaseBlocked()){releaseDue=Date.now()+30000;scheduleRelease();return}
 const serial=releaseSerial
 releaseBusy=true
 releaseDue=Date.now()+15*60*1000
 try{
  const status=await fetch('/api/sync',{signal:AbortSignal.timeout(5000)})
  if(!status.ok)return
  const device=await status.json()
  if(!device.Enabled||device.Pending||serial!==releaseSerial||suspended())return
  const resp=await releaseRequest(false,AbortSignal.timeout(30000))
  if(!resp.ok)return
  const d=await resp.json()
  if(serial!==releaseSerial)return
  if(suspended()||releaseBlocked()){releaseDue=Date.now()+30000;return}
  releaseDue=Date.now()+releaseInterval
  if(!$('updates').hidden&&$('openRelease').hidden)showRelease(d)
  offerRelease(d)
 }catch{}finally{releaseBusy=false;scheduleRelease()}
}
$('skipVersion').onclick=()=>{noticeVersions.forEach(skipVersion);releaseNotice.close()}
$('laterVersion').onclick=()=>releaseNotice.close()
$('reviewVersion').onclick=()=>{
 releaseNotice.close()
 phoneNavigate('devices')
 $('updates').hidden=false
 showRelease(noticeInfo)
 $('updates').scrollIntoView({block:'center'})
}
function versionRow(label,value,hint){
 return '<span class="versionRow"><span>'+esc(label)+'</span><b>'+esc(String(value||'未上报'))+'</b><span>'+esc(hint||'')+'</span></span>'
}
function releaseNodes(text,relays){
 const entries=new Map()
 for(const line of (text||'').split('\n')){
  const [host,build,hint]=line.split(' · ')
  if(!host||!build)continue
  entries.set(host,[build==='不可用'?'未获取':build,build==='不可用'?(hint||'版本查询失败'):hint])
 }
 for(const node of relays||[]){
  if(!node.host||entries.has(node.host))continue
  entries.set(node.host,['—',node.disabled?'已停用':node.type==='tcp'?'外部 TCP，无托管核心':'未列入设备同步节点'])
 }
 if(!entries.size)return ''
 const rows=[...entries].map(([host,[build,hint]])=>versionRow(host,build,hint)).join('')
 return '<details class="releaseNodes"><summary>中转节点版本 · '+entries.size+'</summary>'+rows+'</details>'
}
function showRelease(d){
 const get=$('getRelease'),open=$('openRelease'),status=$('releaseStatus')
 open.hidden=true
 const target=packageVersion(d),required=needsInstall(d)
 const appStatus=target?(required?'需要安装 '+target:'完整安装包 '+target+'（可选）'):d.status
 const coreStatus=d.newCore?'可切换至 '+d.newCore:required&&d.local?.startsWith('android-')?'随应用更新':d.last||'运行中'
 status.innerHTML=versionRow('运行中应用',d.local,appStatus)+versionRow('转发核心',d.core,coreStatus)+
  releaseNodes(d.nodes,state?.config?.relays)
 $('getRelease').textContent=required?'下载并校验安装包':'下载完整安装包'
 $('upgradeCore').hidden=!d.newCore
 $('rollbackCore').hidden=!d.rollback
 $('rollbackRules').hidden=!d.ruleRollback
 get.hidden=!d.available
 if(d.file){
  open.hidden=false
  open.href=/^\?(android|app)/.test(location.search)?'portrelay://install':'/api/package'
  open.textContent=location.search.includes('android')?'打开系统安装器':'保存安装包 · '+d.file
 }
}
async function checkRelease(download){
 releaseSerial++
 releaseDue=Date.now()+releaseInterval
 scheduleRelease()
 const check=$('checkRelease'),get=$('getRelease'),open=$('openRelease'),status=$('releaseStatus')
 check.disabled=true;get.hidden=open.hidden=true
 status.textContent=download?'正在下载并校验安装包…':'正在检查本机和节点版本…'
 try{
  const r=await releaseRequest(download)
  if(!r.ok)throw Error(await r.text())
  const d=await r.json()
  showRelease(d)
 }catch(e){status.textContent=e.message}finally{check.disabled=false}
}
$('checkRelease').onclick=()=>checkRelease(false)
$('getRelease').onclick=()=>checkRelease(true)

let webChecking=false,webChecked=0,webPending=false
function applyWebUpdate(){
 if(!webPending||suspended()||dirty||busy||syncWorking||document.querySelector('dialog[open]')||!$('inviteBox').hidden||$('pairToken').value||document.activeElement.matches('input,textarea,select'))return
 const u=new URL(location.href)
 u.searchParams.set('ota',Date.now())
 u.searchParams.delete('builtin')
 location.replace(u.href)
}
async function refreshWeb(manual=false,reset=false){
 if(webChecking||(!manual&&(suspended()||new URLSearchParams(location.search).has('builtin'))))return
 if(!manual&&Date.now()-webChecked<900000){applyWebUpdate();return}
 webChecking=true
 const status=$('webStatus')
 if(manual)status.textContent='正在检查页面…'
 try{
  if(!manual){
   const d=await (await fetch('/api/sync')).json()
   if(!d.Enabled||d.Pending)return
  }
  const r=await fetch('/api/sync',{method:'POST',headers:{'X-PortRelay':'save','Content-Type':'application/json'},body:JSON.stringify({Action:reset?'webReset':'webUpdate'})})
  if(!r.ok)throw Error(await r.text())
  const d=await r.json()
  webChecked=Date.now()
  // The cache may already have been refreshed by another window or the core.
  webPending=webPending||manual||!!d.changed
  status.innerHTML=versionRow('管理页面',d.version,webPending?'结束编辑后自动刷新':d.source)+versionRow('调度策略',d.rules?'v'+d.rules:'','随页面动态更新')
  applyWebUpdate()
 }catch(e){if(manual)status.textContent=e.message}finally{webChecking=false}
}
$('checkWeb').onclick=()=>refreshWeb(true)
$('resetWeb').onclick=()=>refreshWeb(true,true)
window.addEventListener('pageshow',scheduleRelease)
window.addEventListener('pagehide',()=>clearTimeout(releaseTimer))
document.addEventListener('visibilitychange',scheduleRelease)
window.addEventListener('pageshow',()=>refreshWeb())
document.addEventListener('visibilitychange',()=>refreshWeb())
window.addEventListener('hashchange',applyWebUpdate)
document.addEventListener('close',()=>setTimeout(applyWebUpdate,200),true)

document.addEventListener('focusout',()=>{if(webPending)setTimeout(applyWebUpdate,250)})

for(const id of ['upgradeCore','rollbackCore','rollbackRules']){
 $(id).onclick=async()=>{
  if(!confirm(id==='rollbackRules'?'切换到上一版调度策略？':'切换核心会保留现有转发连接，新连接可能需要短暂重试。继续吗？'))return
  const status=$('releaseStatus')
  $(id).disabled=true
  status.textContent=id==='upgradeCore'?'正在下载并校验核心…':'正在切换…'
  try{
   const r=await fetch('/api/sync',{method:'POST',headers:{'X-PortRelay':'save','Content-Type':'application/json'},body:JSON.stringify({Action:id})})
   if(!r.ok)throw Error(await r.text())
   const d=await r.json()
   if(d?.switch){status.textContent='正在切换并检查新核心…';await new Promise(resolve=>setTimeout(resolve,3000))}
   await checkRelease(false)
  }catch(e){status.textContent=e.message}finally{$(id).disabled=false}
 }
}

// Keep the existing page controls as the source of truth on phones.
const phoneTabs={all:'仪表盘',groups:'线路',routes:'映射',flows:'连接',utilities:'工具'}
const phoneMore={nodes:'中转节点',topology:'网络拓扑',devices:'设备同步'}
const phoneLink=([k,name])=>'<button data-page="'+k+'"><span>'+icon(k)+'</span>'+name+'</button>'
$('utilities').insertAdjacentHTML('afterbegin','<div id="phoneMore">'+Object.entries(phoneMore).map(phoneLink).join('')+'</div>')
document.body.insertAdjacentHTML('beforeend','<div id="phoneDock" role="navigation" aria-label="页面">'+Object.entries(phoneTabs).map(phoneLink).join('')+'</div>')
$('title').insertAdjacentHTML('beforebegin','<button id="phoneBack" aria-label="返回工具"><svg viewBox="0 0 24 24" width="22" height="22" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M20 12H4m8-8-8 8 8 8"/></svg></button>')
$('normalActions').insertAdjacentHTML('beforebegin','<div id="phoneActions"><button data-page="devices" aria-label="设备同步">'+icon('devices')+'</button><button data-page="topology" aria-label="网络拓扑">'+icon('topology')+'</button></div>')
function phoneNavigate(k){
 const tab=document.querySelector('nav [data-view="'+k+'"]')
 if(!tab)return
 if(k===view){window.scrollTo(0,0);return}
 tab.click()
}
function phoneHighlight(k){
 const more=Object.hasOwn(phoneMore,k)
 $('phoneBack').hidden=!more
 document.querySelectorAll('#phoneDock button').forEach(b=>{
  if(b.dataset.page===(more?'utilities':k))b.setAttribute('aria-current','page')
  else b.removeAttribute('aria-current')
 })
}
phoneHighlight('all')
document.addEventListener('click',e=>{
 const b=e.target.closest('button')
 if(!b)return
 if(b.dataset.view)phoneHighlight(b.dataset.view)
 if(b.dataset.page)phoneNavigate(b.dataset.page)
})
$('phoneBack').onclick=()=>phoneNavigate('utilities')
window.portRelayBack=()=>{
 if(releaseNotice.open)releaseNotice.close()
 else if($('drawer').open)closePanel()
 else if(view==='flows'&&selectedID){selectedID='';drawFlows(true)}
 else if(Object.hasOwn(phoneMore,view))phoneNavigate('utilities')
 else if(view!=='all')phoneNavigate('all')
 else return false
 return true
}

// Older WebView builds can report light mode even when the native theme is dark.
if(new URLSearchParams(location.search).has('android')){
 const style=document.querySelector('style'),css=style.textContent
 window.portRelayTheme=dark=>{
  const mode=dark?'dark':'light'
  if(document.documentElement.style.colorScheme===mode)return
  document.documentElement.style.colorScheme=mode
  style.textContent=css.split('(prefers-color-scheme:dark)').join(dark?'(min-width:0px)':'(max-width:0px)')
 }
 const theme=new URLSearchParams(location.search).get('theme')
 if(theme)window.portRelayTheme(theme==='dark')
}

function diagnosticText(d){
 if(!d)return '暂无诊断'
 return [d.TCP,d.Sent?'QUIC DATAGRAM · 往返丢包 '+Math.round(100*(1-d.Received/d.Sent))+'%（收到 '+d.Received+'/'+d.Sent+'）'+(d.Received?' · RTT '+meshMS(d.RTT):''):d.Datagram,clock(d.At*1000)].filter(Boolean).join(' · ')
}
function hourlyBars(history){
 const hour=Math.floor(Date.now()/3600000)
 const bars=Array.from({length:24},(_,i)=>{
  const k=hour-23+i,h=history.find(x=>x.Hour===k)
  const rate=h?.Checks?Math.round(100*h.Success/h.Checks):null
  const text=new Date(k*3600000).getHours()+' 时 · '+(rate==null?'无检测':rate+'% 成功 · '+h.Checks+' 次'+(h.Success?' · '+meshMS(h.MS/h.Success):''))+(h?.Mbps?' · '+mb(h.Mbps):'')
  return '<span title="'+esc(text)+'" aria-label="'+esc(text)+'" style="height:'+Math.max(7,rate||0)+'%;background:'+(rate==null?'currentColor':rate<70?'#dd7454':'#0caa89')+';opacity:'+(rate==null?.2:1)+'"></span>'
 }).join('')
 return bars
}
// Each stream frame contains active flows and a delta of completed flows.
// Rebuild from the bounded snapshot so refreshes never double-count attempts.
function directSamples(mesh,key,paths){
 const first=Math.floor(Date.now()/3600000)-23
 const buckets=new Map(paths.map(p=>[p.label+' '+p.address,new Map()]))
 if(buckets.size)for(const rows of [mesh.recent,mesh.flows])for(const f of rows||[]){
  if(f.listen!==key||f.protocol==='udp'||!f.start)continue
  const Hour=Math.floor(f.start/3600000)
  if(Hour<first||Hour>first+23)continue
  for(const a of f.attempts||[]){
   const series=buckets.get(a.address)
   if(!series)continue
   const h=series.get(Hour)||{Hour,Checks:0,Success:0,MS:0}
   h.Checks++
   if(!a.error){h.Success++;h.MS+=a.ms||0}
   series.set(Hour,h)
  }
 }
 return Object.fromEntries(paths.map(p=>[p.label,[...buckets.get(p.label+' '+p.address).values()]]))
}
function directQuality(p,history,r){
 const title=esc(p.label+' · '+(p.address||'—'))
 const counts=history.reduce((a,h)=>[a[0]+h.Success,a[1]+h.Checks,a[2]+h.MS],[0,0,0])
 const [ok,total,ms]=counts
 const rate=total?Math.round(100*ok/total)+'%（成功 '+ok+'/'+total+'）'+(ok?' · 平均 '+(ms?'约 '+meshMS(ms/ok):'&lt;1 ms'):''):'暂无样本'
 const last=p.last
 const recent=last?.at?'最近 TCP 建连 · '+(last.error?'失败 · '+esc(last.error):last.ms===0?'&lt;1 ms':meshMS(last.ms))+' · '+esc(last.at):'暂无 TCP 建连记录'
 const details=r.protocol==='udp'?'UDP 会话不提供 TCP 建连样本。':'按当前核心保留的连接记录统计（最多 2000 条已结束连接及当前连接），按连接开始时间分组。'
 return '<div class="directQuality"><div class="netFoot">'+title+' · 近 24 小时 TCP 建连成功率 · 灰色为无样本</div><div class="qualityBars">'+hourlyBars(history)+'</div><div class="netFoot">'+rate+' · '+recent+'</div><details class="netHint"><summary>统计说明</summary>'+details+'直连不经过中转控制端口，无中转 TLS 和 QUIC 丢包数据。</details></div>'
}
function qualitySummary(p,t,s,chosenDirect,directHistory,r){
 if(!p&&!chosenDirect)return ''
 const direct=t.policy?.direct==='prefer'?(t.retry>0?'直连冷却 '+t.retry+' 秒':'直连优先，失败后尝试中转'):'中转'
 const why=t.selectionReason||(t.preference==='bandwidth'?'剩余带宽优先':'低延迟与稳定性优先')
 const reason=t.policy?.direct==='only'?'仅直连':[direct,t.spill?'负载分流':t.large?'大流量':'小流量',why].join(' · ')
 const order=t.policy?.direct==='only'?'':(t.candidates||[]).join(' › ')
 const preview='<div class="netFoot">新连接预选 · '+esc(reason)+' '+esc(order)+'</div>'
 if(chosenDirect)return preview+directQuality(chosenDirect,directHistory[chosenDirect.label],r)
 const bars=hourlyBars(s.mesh.history?.[p.host]||[])
 return preview+'<div class="netFoot">'+esc(p.host)+' · 近 24 小时检测成功率 · 灰色为无样本</div><div class="qualityBars">'+bars+'</div><div class="netFoot">'+esc(diagnosticText(s.mesh.diagnostics?.[p.host]))+'</div>'
}
let diagnosticReport=''
$('runDiagnostic').onclick=async()=>{
 const b=$('runDiagnostic'),status=$('diagnosticStatus')
 b.disabled=true;$('copyDiagnostic').disabled=true;status.textContent='正在验证 TCP、TLS 和 QUIC 数据报…'
 try{
  const resp=await fetch('/api/diagnose',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:'{}',signal:AbortSignal.timeout(19000)})
  if(!resp.ok)throw Error(await resp.text())
  const results=await resp.json()
  const lines=Object.entries(results).map(([h,d])=>h+' · '+(state.interfaces?.[h]||'系统路由')+' · '+diagnosticText(d))
  diagnosticReport=['PortRelay · '+new Date().toLocaleString(),...lines].join('\n')
  $('diagnosticResults').innerHTML=lines.map(line=>'<p>'+esc(line)+'</p>').join('')
  status.textContent=lines.length?'已完成 · 仅检测到入口的链路':'没有可测节点'
  $('copyDiagnostic').disabled=!lines.length
 }catch(e){status.textContent=e.message}finally{b.disabled=false}
}
$('copyDiagnostic').onclick=async()=>{
 try{await navigator.clipboard.writeText(diagnosticReport);$('diagnosticStatus').textContent='报告已复制'}catch{$('diagnosticStatus').textContent='请手动复制下方报告'}
}

function lanRow(peer,x={}){
 const box=document.createElement('div')
 box.className='grid lanRule'
 const field=(key,label,placeholder='',type='text')=>'<label>'+label+'<input data-lan="'+key+'" type="'+type+'" placeholder="'+placeholder+'" value="'+esc(String(x[key]??''))+'"></label>'
 const check=(key,label)=>'<label class="toggle"><input type="checkbox" data-lan="'+key+'" '+(x[key]?'checked':'')+'>'+label+'</label>'
 box.innerHTML=(peer?field('IP','对端虚拟 IP','10.91.1.2')+field('PublicKey','对端公钥')+field('Endpoint','对端可达地址','IP:端口，可留空等待连接'):
 field('Peer','对端虚拟 IP')+field('Local','本机端口','','number')+field('Remote','虚拟端口','','number')+check('UDP','UDP（默认 TCP）')+check('Share','共享本机服务（默认访问对端）'))+'<button>移除</button>'
 box.querySelector('button').onclick=()=>box.remove()
 $(peer?'lanPeers':'lanPorts').append(box)
}
$('addPeer').onclick=()=>lanRow(true)
$('addPort').onclick=()=>lanRow(false)
let lanAccess=null,lanBusy=false
async function refreshLANStatus(){
 const r=await fetch('/api/lan',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:'{}'})
 if(r.ok)drawLANStatus(await r.json())
}
$('lanVPN').onclick=()=>location.href=$('lanVPN').dataset.active==='yes'?'portrelay://lan-off':'portrelay://lan-on'
$('lanDesktopDisconnect').onclick=async()=>{
 $('lanDesktopError').textContent=''
 try{
  const r=await fetch('/api/lan?detach=1',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:'{}'})
  if(!r.ok)throw Error(await r.text())
  drawLANStatus(await r.json())
 }catch(e){$('lanDesktopError').textContent=e.message}
}
$('lanRouteCheck').onclick=async()=>{
 const button=$('lanRouteCheck'),status=$('lanRouteResult')
 button.disabled=true
 status.textContent='正在只读检查已保存的虚拟地址…'
 try{
  const r=await fetch('/api/lan?preflight=1',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:'{}'})
  if(!r.ok)throw Error(await r.text())
  const data=await r.json()
  status.textContent='未发现路由冲突 · '+data.checked.join('、')+'。连接前将再次检查。'
 }catch(e){status.textContent=e.message}finally{button.disabled=false}
}
function drawLANStatus(x){
 if(Object.hasOwn(x,'canCheckRoutes'))$('lanRouteCheck').dataset.supported=String(x.canCheckRoutes)
 $('lanRouteCheck').hidden=$('lanRouteCheck').dataset.supported!=='true'||x.systemActive
 const windows=x.systemPlatform==='windows'
 const validPID=Number.isSafeInteger(x.systemPID)&&x.systemPID>0&&x.systemPID<=4294967295
 $('lanDesktop').hidden=!windows&&x.systemPlatform!=='darwin'
 $('lanDesktopConnect').textContent=windows?(validPID?'& "$env:ProgramFiles\\PortRelay LAN\\PortRelayLAN.exe" '+x.systemPID:''):'sudo -k -- /Library/PrivilegedHelperTools/local.portrelay.lan'
 $('lanDesktopConnect').hidden=!x.systemHelper||!x.systemReady||x.systemActive||(windows&&!validPID)
 $('lanDesktopDisconnect').hidden=!x.systemActive
 $('lanDesktopHint').textContent=x.systemActive?'系统网卡已连接 · 仅路由获授权的虚拟 IP。断开后仍可使用本机端口。':
  !x.systemReady?'启用受管模式并授权至少一条访问规则后，可连接系统网卡。':
  x.systemHelper?(windows?'在同一用户的管理员 PowerShell 中运行，下方进程号随核心重启变化。确认虚拟地址及端口后保持窗口打开。':'在系统终端运行下方命令并核对地址。仅添加对端主机路由，不修改默认网关和 DNS。'):'尚未检测到受保护的系统组件。请由管理员安装已签名的 PortRelay LAN 组件并重启核心。当前可使用本机端口。'

 const shell=new URLSearchParams(location.search)
 $('lanSystem').hidden=x.systemPlatform!=='android'||!shell.has('android')||shell.get('lanVPN')!=='1'||!Object.hasOwn(x,'systemActive')
 $('lanVPN').textContent=x.systemActive?'断开系统网卡':'连接系统网卡'
 $('lanVPN').dataset.active=x.systemActive?'yes':'no'
 $('lanVPN').disabled=!x.systemActive&&!x.systemReady
 patchHTML($('lanLinks'),Object.entries(x.links||{}).sort().map(([ip,v])=>'<div class="remoteLine"><span>'+esc(ip)+' · 已发送 · 直连 '+size(v.Direct)+' / 中转 '+size(v.Relay)+(v.RTT?' · 往返 '+meshMS(v.RTT):'')+(v.Misses?' · 探测未响应 '+Number(v.Misses)+' 次':'')+'</span><b>'+esc(v.Status)+(v.Status==='P2P 直连'&&v.RelayReady?' · 中转就绪':'')+'</b></div>').join(''))
 $('lanStatus').textContent=x.error||(x.active?'虚拟网络运行中 · '+(x.allowed??x.config.Ports?.length??0)+' 条生效规则':'虚拟网络未启用')
}
function renderLANAccess(p){
 lanAccess=p
 const members=p?.Members||[],rules=p?.Rules||[]
 const names=new Map(members.map(m=>[m.ID,m.Name+' · '+m.IP]))
 $('lanAdmin').hidden=!p?.Admin
 $('lanMembers').replaceChildren()
 $('lanPermissions').replaceChildren()
 for(const sel of ['lanFrom','lanTo']){
  const el=$(sel),old=el.value
  el.replaceChildren(...members.map(m=>new Option(names.get(m.ID),m.ID)))
  if(names.has(old))el.value=old
  else if(sel==='lanTo'&&members.length>1)el.selectedIndex=1
 }
 for(const member of members){
  const row=document.createElement('p')
  row.style.overflowWrap='anywhere'
  row.textContent=(member.ID===p.Self?'本机 · ':'')+names.get(member.ID)+' · '+member.PublicKey
  $('lanMembers').append(row)
 }
 for(const rule of rules){
  const row=document.createElement('div')
  row.className='remoteLine'
  const label=document.createElement('span')
  label.textContent=names.get(rule.From)+' → '+names.get(rule.To)+' · '+(rule.UDP?'UDP':'TCP')+' '+rule.Port
  row.append(label)
  if(p.Admin){
   const del=document.createElement('button')
   del.textContent='撤销'
   del.onclick=()=>{if(confirm('撤销 '+label.textContent+' 的访问授权？'))lanPolicyAction('lanDeny',rule)}
   row.append(del)
  }
  $('lanPermissions').append(row)
 }
 $('lanGrant').disabled=members.length<2
 $('lanPolicyNote').textContent=p?(names.has(p.Self)?'本机已登记':'本机未登记')+' · '+rules.length+' 条授权'+(p.Admin&&members.length<2?' · 请先在两台设备上登记公钥':''):''
}
async function lanPolicyAction(action,rule){
 if(lanBusy)return
 lanBusy=true
 $('lanPolicyNote').textContent='正在同步权限…'
 try{
  const result=await remoteAPI({Action:action,Rule:rule,Base:lanAccess?.Revision||0})
  renderLANAccess(JSON.parse(result.policy))
  await refreshLANStatus()
 }catch(e){$('lanPolicyNote').textContent=e.message}
 finally{lanBusy=false}
}
$('lanPolicy').onclick=()=>lanPolicyAction('lanPolicy')
$('lanEnroll').onclick=()=>{
 if(confirm('将已保存的虚拟 IP 和本机 WireGuard 公钥登记到配置中心？管理设备和获授权对端可查看，释放地址时移除。'))lanPolicyAction('lanEnroll')
}
$('lanGrant').onclick=()=>{
 const rule={From:$('lanFrom').value,To:$('lanTo').value,Port:Number($('lanVirtualPort').value),UDP:$('lanProtocol').value==='udp'}
 if(!rule.From||!rule.To||rule.From===rule.To||!Number.isInteger(rule.Port)||rule.Port<1||rule.Port>65535){
  $('lanPolicyNote').textContent='请选择两台不同设备和有效的虚拟端口'
  return
 }
 if(confirm('请核对双方设备公钥。允许所选设备访问此虚拟端口？'))lanPolicyAction('lanGrant',rule)
}
let savedManaged=false
async function lanSettings(save){
 const read=id=>[...$(id).children].map(el=>Object.fromEntries([...el.querySelectorAll('[data-lan]')].map(x=>[x.dataset.lan,x.type==='checkbox'?x.checked:x.type==='number'?Number(x.value):x.value.trim()])))
 const cfg={Assist:$('lanAssist').checked,Managed:$('lanManaged').checked,Enabled:$('lanEnabled').checked,IP:$('lanIP').value.trim(),Listen:Number($('lanPort').value),Peers:read('lanPeers'),Ports:read('lanPorts')}
 if(save&&savedManaged&&!cfg.Managed&&!confirm('关闭受管模式后，仅按本机设置开放端口，中心撤销将不再生效。继续？'))return
 $('lanOpen').disabled=$('lanSave').disabled=true
 try{
  const res=await fetch('/api/lan'+(save?'?save=1':''),{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:JSON.stringify(save?cfg:{})})
  if(!res.ok)throw Error(await res.text())
  const x=await res.json(),c=x.config
  drawLANStatus(x)
  $("lanRouteResult").textContent=""
  savedManaged=$('lanManaged').checked=!!c.Managed
  $('lanAssist').checked=!!c.Assist
  $('lanKey').value=x.publicKey;$('lanIP').value=c.IP||'10.91.1.1';$('lanPort').value=c.Listen||51820;$('lanEnabled').checked=c.Enabled
  $('lanPeers').replaceChildren();$('lanPorts').replaceChildren()
  for(const p of c.Peers||[])lanRow(true,p)
  for(const p of c.Ports||[])lanRow(false,p)
  $('lanEditor').hidden=false
  if(c.Managed&&x.canCheckRoutes&&!x.systemActive&&!suspended())$('lanRouteCheck').click()
  discoverIfVisible()
 }catch(e){$('lanStatus').textContent=e.message}finally{$('lanOpen').disabled=$('lanSave').disabled=false}
}
for(const action of ['lanAllocate','lanRelease'])$(action).onclick=async()=>{
 const release=action==='lanRelease',msg=$('lanAddressNote')
 if(release&&!confirm('释放配置中心为本机保留的地址并撤回名片？其他成员可重新分配此地址。'))return
 $('lanAllocate').disabled=$('lanRelease').disabled=$('lanSave').disabled=true
 try{
  const result=await remoteAPI({Action:action})
  if(release){renderLANAccess(null);msg.textContent=result.status;return}
  if(!result.address)throw Error('配置中心未返回地址')
  if([...$('lanPeers').querySelectorAll('[data-lan="IP"]')].some(el=>el.value.trim()===result.address))throw Error('分配地址与已配置的对端冲突，请先核对可信设备列表')
  $('lanIP').value=result.address
  msg.textContent='已为本机保留 '+result.address+'，请保存并应用。'
 }catch(e){msg.textContent=e.message}
 finally{$('lanAllocate').disabled=$('lanRelease').disabled=$('lanSave').disabled=false}
}
$('lanAssist').onchange=()=>{if($('lanAssist').checked)$('lanManaged').checked=true}
$('lanManaged').onchange=()=>{if(!$('lanManaged').checked)$('lanAssist').checked=false}
$('lanOpen').onclick=()=>lanSettings(false)
$('lanSave').onclick=()=>lanSettings(true)

function segmentData(mesh,r){
 const report=mesh.links,now=Date.now()/1000
 const links=(report?.links||[]).map(x=>({...x,at:report.at,stale:!mesh.linksFresh}))
 for(const [from,paths] of Object.entries(mesh.paths?.[r.listen]||{})){
  for(const {via,loss} of paths){
   if(!via||!loss||loss.sent!==16)continue
   const i=links.findIndex(x=>x.from===from&&x.to===via)
   const row={...loss,from,to:via,native:true,stale:now-loss.at>=600||loss.at>now+60}
   if(i<0)links.push(row)
   else if(links[i].at<loss.at)links[i]=row
  }
 }
 if(!links.length)return null
 return {links,at:Math.max(...links.map(x=>x.at)),fresh:links.some(x=>!x.stale),interface:report?(report.interface||'系统路由'):'节点自测'}
}
function selectedSegments(mesh,r,p){
 const links=segmentData(mesh,r)?.links
 if(!links||!p||p.external)return []
 const target=r.direct?meshDestination(r):''
 const nodes=meshNodes(p),legs=[['入口','local',p.host],...nodes.slice(1).map((h,i)=>['节点间',nodes[i],h]),['末段',nodes.at(-1),target]]
 return legs.map(([label,from,to])=>({label,edge:links.find(x=>x.from===from&&x.to===to)})).filter(x=>x.edge)
}
function lossCounts(x,direction){
 return [direction===2?x.arrived:x.sent,direction===1?x.arrived:x.returned]
}
function lossText(x,direction){
 const [total,ok]=lossCounts(x,direction)
 return total?((total-ok)*100/total).toFixed(1)+'%':'无样本'
}
let segmentReport=''
function drawSegments(mesh,r,p){
 const panel=$('segmentPanel'),report=segmentData(mesh,r)
 panel.hidden=false
 $('copySegments').disabled=!report
 $('segmentStatus').textContent=report?' · '+report.links.length+' 条 · '+clock(report.at*1000)+(report.fresh?'':' · 已过期'):' · 尚未测量'
 if(!report){
  $('segmentRows').replaceChildren()
  $('segmentHelp').textContent='可点击「检测路径」测量兼容的双跳节点。入口与目标分段详测可在管理机运行 python3 scripts/measure-links.py。'
  return
 }
 const direction=$('segmentMetric').selectedIndex,scope=$('segmentScope').selectedIndex
 const rows=scope===1?selectedSegments(mesh,r,p).map(x=>x.edge):report.links.filter(x=>!scope||x.returned<x.sent)
 const label=x=>x==='local'?'本机':x
 const lines=[new Date(report.at*1000).toLocaleString()+' · '+(report.interface||'系统路由')+' · '+(report.fresh?'有效':'已过期'),'链路\t发出\t到达\t返回\t往返丢包\t去程丢包\t回程未返回\tRTT 中位数']
 const html=rows.map(x=>{
  const [total,ok]=lossCounts(x,direction)
  const path=label(x.from)+' → '+x.to+(x.native?' · 节点自测 '+clock(x.at*1000):'')+(x.stale?' · 已过期':''),ms=x.returned?meshMS(x.medianMS):'—'
  lines.push([path,x.sent,x.arrived,x.returned,...[0,1,2].map(d=>lossText(x,d)),ms].join('\t'))
  const level=total&&ok/total<=.5?'bad':total&&ok===total?'good':''
  return '<div class="segmentRow"><b>'+esc(path)+'</b><span>'+x.sent+' 发 · '+x.arrived+' 到 · '+x.returned+' 回</span><span>RTT '+ms+'</span>'+chip(lossText(x,direction),level)+'</div>'
 }).join('')
 segmentReport=lines.join('\n')
 patchHTML($('segmentRows'),html||'<p>当前范围没有样本</p>')
 $('segmentHelp').textContent=(report.fresh?'仅匹配出口的有效入口和末段样本用于 UDP 选路。':'样本已过期，不参与选路。')+'临时端口 · '+(report.interface||'系统路由')+' · RTT 为往返中位数。节点间走 TCP/TLS，此段 UDP 结果仅供参考。回程分母为到达数。'
}
for(const id of ['segmentMetric','segmentScope'])$(id).onchange=()=>{meshCache='';drawMesh(state)}
$('copySegments').onclick=async()=>{
 try{await navigator.clipboard.writeText(segmentReport);$('segmentHelp').textContent='当前范围的明细已复制'}catch{$('segmentHelp').textContent='剪贴板不可用，请手动复制'}
}

let nextDiscovery=0
try{$('lanAutoDiscover').checked=localStorage.getItem('lan.autoDiscover')==='1'}catch{}
function lanCardState(c){
 if(c.IP===$('lanIP').value.trim())return '与本机地址冲突'
 for(const row of $('lanPeers').children){
  const sameIP=row.querySelector('[data-lan="IP"]').value.trim()===c.IP
  const sameKey=row.querySelector('[data-lan="PublicKey"]').value.trim()===c.PublicKey
  if(sameIP&&sameKey)return '已添加'
  if(sameIP)return '地址冲突，请核对公钥'
  if(sameKey)return '公钥已存在，请核对地址'
 }
 return ''
}
function discoverIfVisible(){
 if(suspended()||view!=='utilities'||$('lanEditor').hidden||!$('lanAutoDiscover').checked||$('lanDiscover').disabled||Date.now()<nextDiscovery)return
 $('lanDiscover').click()
}
$('lanAutoDiscover').onchange=()=>{
 try{localStorage.setItem('lan.autoDiscover',$('lanAutoDiscover').checked?'1':'0')}catch{}
 nextDiscovery=0;discoverIfVisible()
}
for(const action of ['lanPublish','lanDiscover','lanWithdraw'])$(action).onclick=async()=>{
 nextDiscovery=Date.now()+30000
 const msg=$('lanMessage'),list=$('lanCards')
 for(const b of ['lanPublish','lanDiscover','lanWithdraw'])$(b).disabled=true
 try{
  const r=await fetch('/api/sync',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:JSON.stringify({Action:action})})
  if(!r.ok)throw Error(await r.text())
  const cards=JSON.parse((await r.json()).cards)
  list.replaceChildren()
  msg.textContent=({lanPublish:'本机已发布 · ',lanWithdraw:'已撤回 · ',lanDiscover:''})[action]+'发现 '+cards.length+' 台设备'
  for(const c of cards){
   const row=document.createElement('div'),add=document.createElement('button')
   row.style.overflowWrap='anywhere'
   row.textContent=c.Name+' · '+c.IP+' · UDP '+c.Listen+' · '+c.PublicKey+' '
   const conflict=lanCardState(c)
   add.textContent=conflict||'填入可信设备'
   add.disabled=!!conflict
   add.onclick=()=>{
    if(Date.now()>=c.Until*1000){msg.textContent='名片已过期，请刷新';return}
    const problem=lanCardState(c);if(problem){msg.textContent=problem;return}
    lanRow(true,c);add.disabled=true;msg.textContent='请核对公钥，按需填写可达地址并保存。'
   }
   row.append(add);list.append(row)
  }
 }catch(e){msg.textContent=e.message}
 finally{for(const b of ['lanPublish','lanDiscover','lanWithdraw'])$(b).disabled=false}
}

async function remoteAPI(data,signal){
 const r=await fetch('/api/sync',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:JSON.stringify(data),signal})
 if(!r.ok)throw Error((await r.text()).trim())
 return r.json()
}
function closeRemote(){
 clearTimeout(remoteTimer)
 remoteController?.abort()
 remoteTarget=''
 $('remotePanel').hidden=true
 $('remoteTools').hidden=true
 $('remoteBody').replaceChildren()
}
$('remoteClose').onclick=closeRemote
function drawPermissions(d,paired,admin){
 $('remotePermissions').hidden=!paired||admin
 if(!permissionBusy)$('remoteLevel').value=d.RemoteLevel||''
 const pending=d.RemotePending
 remoteNonce=pending?.Nonce||''
 $('remotePending').hidden=!pending
 $('remoteQuestion').textContent=pending?(pending.Kind==='restart'?'管理设备请求重启核心，现有连接将断开。':'管理设备请求下载并校验更新，安装需在本机完成。')+' 有效至 '+clock(pending.Until*1000):''
 $('remoteResult').textContent=d.RemoteResult||''
 if(remoteTarget&&(!admin||!d.Devices?.some(v=>v.ID===remoteTarget&&!v.Pending)))closeRemote()
}
async function permissionAction(data){
 if(permissionBusy)return
 permissionBusy=true
 for(const id of ['remoteLevel','remoteAccept','remoteReject'])$(id).disabled=true
 try{
  const result=await remoteAPI(data)
  if(result?.file){
   showRelease(result)
   $('updates').scrollIntoView({block:'nearest'})
  }
  $('syncFeedback').textContent=''
 }catch(e){$('syncFeedback').textContent=e.message}
 finally{
  permissionBusy=false
  for(const id of ['remoteLevel','remoteAccept','remoteReject'])$(id).disabled=false
  syncInfo=null
  const r=await fetch('/api/sync')
  if(r.ok)drawDevices(await r.json())
 }
}
$('remoteLevel').onchange=e=>{
 const level=e.target.value
 if(level&&!confirm('允许管理设备查看运行摘要'+(level==='diagnostics'?'并发起诊断和测速，可能消耗移动数据':'')+'？')){e.target.value=syncInfo?.RemoteLevel||'';return}
 permissionAction({Action:'remoteLevel',Direction:level})
}
for(const id of ['remoteAccept','remoteReject'])$(id).onclick=()=>permissionAction({Action:'remoteConfirm',Code:remoteNonce,Allow:id==='remoteAccept'})
function drawRemoteSnapshot(x){
 const power=x.Power
 const stats=[x.Forwarding?'转发开启':'转发已暂停','运行 '+elapsed(x.Uptime),x.Count+' 个连接',power?power.Transport+' · 电量 '+power.Level+'%'+(power.Charging?' · 充电中':''):'',x.Testing?'测速中':'',x.Checking?'诊断中':'',x.Result].filter(Boolean)
 const flow=v=>'<div class="remoteLine"><span>'+esc([v.Name,v.Protocol,v.Line].filter(Boolean).join(' · '))+'</span><span>'+esc([v.Status==='failed'?'失败':'',elapsed(v.Seconds),'↓ '+size(v.Download),'↑ '+size(v.Upload)].filter(Boolean).join(' · '))+'</span></div>'
 const group=(title,rows,render)=>'<h4>'+title+'</h4>'+(rows?.map(render).join('')||'<p>暂无记录</p>')
 const node=v=>'<div class="remoteLine"><span>'+esc(v.Host)+'</span><span>'+esc([v.State,v.MS>0?v.MS+' ms':'',v.SpeedAt?mb(v.Mbps)+' · '+deviceDate(v.SpeedAt):'',v.Sent?'UDP '+v.Received+'/'+v.Sent+' · '+deviceDate(v.Tested):''].filter(Boolean).join(' · '))+'</span></div>'
 $('remoteTools').hidden=x.Level!=='diagnostics'
 patchHTML($('remoteBody'),'<p>'+esc(stats.join(' · '))+'</p><b>↓ '+size(x.DownRate)+'/s　↑ '+size(x.UpRate)+'/s</b><p>累计下载 '+size(x.Download)+' · 上传 '+size(x.Upload)+'</p>'+group('节点质量',x.Nodes,node)+group('活跃连接 · 最多 40 条',x.Connections,flow)+group('连接日志 · 最近 20 条',x.Log,flow))
}
function showRemote(id){
 closeRemote()
 const d=syncInfo?.Devices?.find(v=>v.ID===id)
 if(!d)return
 remoteTarget=id
 $('remotePanel').hidden=false
 $('remoteTitle').textContent=d.Alias||d.Name||'远程设备'
 $('remoteNote').textContent='正在读取运行摘要…'
 $('remotePanel').scrollIntoView({block:'nearest'})
 refreshRemote()
}
async function refreshRemote(kind=''){
 const id=remoteTarget
 if(!id||view!=='devices'||suspended())return
 clearTimeout(remoteTimer)
 remoteController?.abort()
 const c=remoteController=new AbortController()
 const timeout=setTimeout(()=>c.abort(),18000)
 try{
  const res=await remoteAPI({Action:kind?'remoteAsk':'remoteView',Direction:kind,ID:id},c.signal)
  if(c!==remoteController||id!==remoteTarget)return
  const data=JSON.parse(res.snapshot)
  $('remoteNote').textContent=(kind?'请求已发送 · ':'')+'采样 '+deviceDate(data.At)+' · 每 5 秒刷新'
  drawRemoteSnapshot(data)
 }catch(e){
  if(c!==remoteController||id!==remoteTarget)return
  $('remoteNote').textContent=e.message
  $('remoteTools').hidden=true
  $('remoteBody').replaceChildren()
 }finally{
  clearTimeout(timeout)
  if(c===remoteController&&id===remoteTarget)remoteTimer=setTimeout(()=>refreshRemote(),5000)
 }
}
$('remoteTools').onclick=e=>{
 const kind=e.target.closest('[data-remote]')?.dataset.remote
 if(kind&&confirm(({diagnose:'发起网络诊断？',speed:'在对端运行测速？可能消耗移动数据。',restart:'请求对端确认重启？',update:'请求对端确认下载更新？'})[kind]))refreshRemote(kind)
}
document.addEventListener('visibilitychange',()=>{if(!document.hidden&&remoteTarget)refreshRemote()})
