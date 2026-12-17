"""Isolated desktop upgrade. Run from the Mac source root after build-release.sh."""
import http.client,json,os,pathlib,shutil,socket,socketserver,subprocess as sp,tempfile,threading,time
root=pathlib.Path.cwd()
class Echo(socketserver.BaseRequestHandler):
 def handle(self):
  while data:=self.request.recv(4096):self.request.sendall(data)
def free():
 with socket.socket() as s:
  s.bind(('127.0.0.1',0));return s.getsockname()[1]
def request(action=None):
 c=http.client.HTTPConnection('127.0.0.1',web,timeout=25)
 h={'Origin':'http://127.0.0.1:'+str(web),'Content-Type':'application/json','X-PortRelay':'save'}
 c.request('POST' if action else 'GET','/api/sync' if action else '/api/menu',json.dumps(dict(Action=action,Host='127.0.0.1',Name='Desktop')) if action else None,h)
 r=c.getresponse();b=r.read();c.close()
 if r.status!=200:raise RuntimeError(b[:110])
 return json.loads(b)
def wait_ready(previous=0):
 deadline=time.time()+16
 while time.time()<deadline:
  try:
   pid=request()['pid']
   if pid!=previous:return pid
  except (OSError,http.client.HTTPException):pass
  time.sleep(.025)
 raise RuntimeError('no new worker')
def ping(s):
 s.sendall(b'old-session');assert s.recv(11)==b'old-session'
with tempfile.TemporaryDirectory() as tmp,socketserver.ThreadingTCPServer(('127.0.0.1',0),Echo) as echo:
 echo.daemon_threads=True
 threading.Thread(target=echo.serve_forever,daemon=True).start()
 d=pathlib.Path(tmp);hub=d/'hub';hub.mkdir()
 web,control,local=free(),free(),free()
 old=d/'old';old.mkdir()
 for file in ('go.mod','go.sum'):shutil.copy(root/file,old)
 for folder in ('internal','icons','web','windows','cmd/portrelay'):
  shutil.copytree(root/folder,old/folder)
 src=old/'internal/release/release.go'
 import re
 s=src.read_text()
 s=re.sub(r'const CoreBuild = [0-9]+','const CoreBuild = 1',s)
 s=re.sub(r'const CoreVersion = ".*"','const CoreVersion = "test-old"',s)
 src.write_text(s)
 # Inject a launch failure into the isolated supervisor only.
 supervisor=old/'internal/core/supervisor.go'
 supervisor.write_text(supervisor.read_text().replace('p, e := launch(bin, path)', '''if _,err:=os.Stat("fail-next");len(raw)>0&&err==nil{os.Remove("fail-next");return fmt.Errorf("test: cannot launch")}
  p, e := launch(bin, path)'''))
 sp.check_call(['go','build','-o','shell','./cmd/portrelay'],cwd=old)
 bin=root/'portrelay-mac'
 sp.check_call([bin,'init'],cwd=hub)
 shutil.copytree(hub/'keys',old/'keys');shutil.copy(hub/'keys/server.crt',old/'keys/127.0.0.1.crt')
 (hub/'state').mkdir();(hub/'state/releases').symlink_to(root/'dist')
 (hub/'server.json').write_text(json.dumps(dict(mode='server',host='127.0.0.1',control=control,ports=[26835,26840],routes=[dict(name='echo',target='127.0.0.1:'+str(echo.server_address[1]))])))
 cfg=dict(mode='client',interface='system',web=f'127.0.0.1:{web}',routes=[dict(name='echo',listen=f'127.0.0.1:{local}',direct='')],relays=[dict(host='127.0.0.1',control=control,ports=[26835,26840])])
 (old/'client.json').write_text(json.dumps(cfg))
 ps=[]
 try:
  ps.append(sp.Popen([bin,'server.json'],cwd=hub))
  ps.append(sp.Popen([old/'shell','client.json'],cwd=old))
  pid=wait_ready();request('setup')
  assert request('checkUpdate')['core']=='test-old'
  with socket.create_connection(('127.0.0.1',local),3) as first:
   ping(first)
   (old/'fail-next').touch()
   assert request('upgradeCore')['switch']=='yes'
   pid=wait_ready(pid);ping(first)
   result=request('checkUpdate')
   assert result['core']=='test-old' and '自动回滚' in result['last']
   print('failed startup automatically recovered')
   assert request('upgradeCore')['switch']=='yes'
   t=time.monotonic();pid=wait_ready(pid);print('worker ready after response',round(time.monotonic()-t,3))
   ping(first)
   with socket.create_connection(('127.0.0.1',local),3) as second:
    ping(second);time.sleep(1.7)
    assert request('checkUpdate')['core']!='test-old'
    request('rollbackCore');pid=wait_ready(pid);time.sleep(1.7)
    assert request('checkUpdate')['core']=='test-old'
    ping(first);ping(second)
    print('signed download, handoff, rollback, both long connections OK')
  request('rollbackCore');pid=wait_ready(pid);time.sleep(1.7)
  def restart():
   ps[-1].terminate();ps[-1].wait(8)
   ps.append(sp.Popen([old/'shell','client.json'],cwd=old))
   wait_ready()
   return request('checkUpdate')
  assert restart()['core']!='test-old'
  ps[-1].terminate();ps[-1].wait(8)
  cached=next((old/'cores').glob('core-*'))
  with cached.open('ab') as f:f.write(b'tamper')
  result=restart()
  assert result['core']=='test-old' and '恢复内置' in result['last']
  print('restart persistence and corrupted cache fallback OK')
 finally:
  for p in ps:p.terminate()
  for p in ps:p.wait(8)
  echo.shutdown()
