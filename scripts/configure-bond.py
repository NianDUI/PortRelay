"""Add a fixed exit route without replacing existing routes or restarting workers."""
import hashlib
import json
from pathlib import Path
import subprocess
import shlex

root = Path(__file__).resolve().parents[1]
route = next(x for x in json.loads((root/'server.json').read_text())['routes'] if x['name']=='portrelay-bond-v1')
for line in reversed((root/'scripts/fleet.txt').read_text().splitlines()):
    if not line.strip() or line.startswith('#'):
        continue
    host,port,*jump=shlex.split(line)
    cmd=['ssh','-o','BatchMode=yes','-o','StrictHostKeyChecking=yes','-o','ConnectTimeout=10','-p',port]
    if jump:
        cmd+=['-J',jump[0]]
    cmd+=['root@'+host]
    data=subprocess.check_output(cmd+['cat /opt/portrelay/server.json'])
    config=json.loads(data)
    if config.get('bondExit') or config['mode']!='server':
        raise ValueError(host)
    found=[x for x in config['routes'] if x['name']==route['name']]
    if found:
        if found!=[route]:
            raise ValueError('同名出口配置冲突 '+host)
        print(host,'已配置')
        continue
    config['routes'].append(route)
    digest=hashlib.sha256(data).hexdigest()
    update="""set -eu
cd /opt/portrelay
umask 077
file=$(mktemp .bond.XXXXXXXX)
trap 'rm -f "$file"' EXIT
cat > "$file"
test "$(sha256sum server.json | cut -d' ' -f1)" = """+digest+"""
cp -pn server.json server.json.before-bond
chown --reference=server.json "$file"
chmod --reference=server.json "$file"
mv "$file" server.json
"""
    subprocess.run(cmd+[update],input=(json.dumps(config,indent=2)+'\n').encode(),check=True)
    print(host,'配置已暂存，待核心热更新')
