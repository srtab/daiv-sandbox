#!/bin/bash
image=ghcr.io/srtab/daiv-sandbox-browser:0.6.0
one='["http://localhost:8000/"]'
two='["http://localhost:8000/", "http://localhost:8000/?second"]'
echo "# Browser image $image ($(docker image inspect --format '{{.Id}}' $image)), run on its own, outside both services."
echo "# docker run --rm --runtime RT --network none -u 1000:1000 -v b3-repro.sh:/tmp/repro.sh:ro --entrypoint sh IMAGE /tmp/repro.sh TABS [direct]"
for rt in runc runsc; do
  echo "## runtime=$rt, saved tabs $one"
  docker run --rm --runtime "$rt" --network none --label daiv.poc.kind=repro -u 1000:1000 -v "$PWD/b3-repro.sh:/tmp/repro.sh:ro" --entrypoint sh "$image" /tmp/repro.sh "$one" 2>&1
  echo "## runtime=$rt, saved tabs $two, then Chromium alone with launch.py's argv"
  docker run --rm --runtime "$rt" --network none --label daiv.poc.kind=repro -u 1000:1000 -v "$PWD/b3-repro.sh:/tmp/repro.sh:ro" --entrypoint sh "$image" /tmp/repro.sh "$two" direct 2>&1
done
