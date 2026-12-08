#!/bin/sh
# Generate DEVELOPMENT RAUC signing keys into image/rauc/keys/dev/ (gitignored).
#
#   ca.cert.pem / ca.key.pem            dev CA; ca.cert.pem becomes the device
#                                       keyring (/etc/rauc/keyring.pem)
#   signing.cert.pem / signing.key.pem  signs bundles
#
# Devices built with dev keys accept any bundle signed with the same dev CA:
# never ship them. Release builds take the keyring and signing pair from CI
# secrets (see image/README.md "Signing keys").
set -eu
dir=$(cd "$(dirname "$0")" && pwd)/keys/dev
if [ -e "$dir/signing.key.pem" ] && [ "${1:-}" != "--force" ]; then
  echo "dev keys already exist in $dir (use --force to replace)"
  exit 0
fi
mkdir -p "$dir"
chmod 700 "$dir"
cd "$dir"

openssl req -x509 -newkey rsa:4096 -nodes -days 3650 \
  -keyout ca.key.pem -out ca.cert.pem \
  -subj "/O=roomnode development/CN=roomnode dev CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null

openssl req -newkey rsa:4096 -nodes \
  -keyout signing.key.pem -out signing.csr.pem \
  -subj "/O=roomnode development/CN=roomnode dev bundle signing" 2>/dev/null

cat >signing.ext <<'EOF'
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid
EOF
openssl x509 -req -in signing.csr.pem -CA ca.cert.pem -CAkey ca.key.pem \
  -CAcreateserial -days 3650 -extfile signing.ext -out signing.cert.pem 2>/dev/null
rm -f signing.csr.pem signing.ext ca.cert.srl
chmod 600 ./*.key.pem

openssl verify -CAfile ca.cert.pem signing.cert.pem
echo "dev keys written to $dir"
