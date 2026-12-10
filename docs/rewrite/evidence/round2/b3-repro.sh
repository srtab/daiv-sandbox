set -u
chromium --version
mkdir -p /tmp/ext && printf '{"manifest_version": 3, "name": "repro", "version": "1.0"}' > /tmp/ext/manifest.json
printf '%s' "$1" > /profile/.daiv-tabs.json
python3 -c "import socket, time; s = socket.socket(); s.bind(('127.0.0.1', 39223)); s.listen(); time.sleep(60)" &
sleep 1
python3 -I /opt/daiv/launch.py --extension /tmp/ext --timeout 10
echo "launch.py exit=$?"
grep -h "Multiple targets" ~/chromium.log | sed 's/^\[[^]]*\] //'
if [ "${2:-}" = direct ]; then
  python3 -I -c "
import json, subprocess, sys
sys.path.insert(0, '/opt/daiv')
import launch
argv = launch.chromium_argv('/tmp/ext', json.loads(sys.argv[1]))
try:
    rc = subprocess.run(argv, capture_output=True, timeout=10).returncode
except subprocess.TimeoutExpired:
    rc = 'still running after 10 s'
print('chromium with launch.py argv, exit', rc)
" "$1"
fi
