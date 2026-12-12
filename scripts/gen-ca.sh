#!/bin/sh
# Writes the dev stack's CAs, upstream leaf and API keys to .secrets/ (or $1). Never overwrites an existing file.
set -eu

dir=${1:-$(cd "$(dirname "$0")/.." && pwd)/.secrets}
mkdir -p "$dir"
dir=$(cd "$dir" && pwd)
cd "$dir"
umask 027

ssl() {
	if command -v openssl >/dev/null 2>&1; then
		openssl "$@"
	else
		docker run --rm -u "$(id -u):$(id -g)" -v "$dir:/out" -w /out golang:1.25-trixie openssl "$@"
	fi
}

rand_hex() {
	od -An -tx1 -N"$1" /dev/urandom | tr -d ' \n'
}

if [ ! -s egress-ca.crt ]; then
	ssl req -x509 -newkey rsa:4096 -nodes -keyout egress-ca.key -out egress-ca.crt -days 3650 \
		-subj "/CN=daiv-sandbox-egress" -addext "keyUsage=critical,keyCertSign,cRLSign"
fi

if [ ! -s upstream-ca.crt ]; then
	ssl req -x509 -newkey rsa:2048 -nodes -keyout upstream-ca.key -out upstream-ca.crt -days 3650 \
		-subj "/CN=daiv-sandbox-upstream-ca" -addext "keyUsage=critical,keyCertSign,cRLSign"
	rm -f upstream.crt
fi

if [ ! -s upstream.crt ]; then
	cat >upstream.ext <<-EOF
		basicConstraints=critical,CA:FALSE
		keyUsage=critical,digitalSignature,keyEncipherment
		extendedKeyUsage=serverAuth
		subjectAltName=DNS:upstream.sandbox.test
		subjectKeyIdentifier=hash
		authorityKeyIdentifier=keyid,issuer
	EOF
	ssl req -new -newkey rsa:2048 -nodes -keyout upstream.key -out upstream.csr -subj "/CN=upstream.sandbox.test"
	ssl x509 -req -in upstream.csr -CA upstream-ca.crt -CAkey upstream-ca.key -set_serial "0x$(rand_hex 16)" \
		-days 3650 -extfile upstream.ext -out upstream.crt
	rm -f upstream.csr upstream.ext
fi

for key in api-key node-api-key; do
	[ -s "$key" ] || printf '%s' "$(rand_hex 32)" >"$key"
done

# Group-readable: the non-root containers read this bind mount through group_add of its group.
chmod 0750 "$dir"
chmod 0640 egress-ca.crt egress-ca.key upstream-ca.crt upstream-ca.key upstream.crt upstream.key api-key node-api-key
echo "secrets in $dir"
