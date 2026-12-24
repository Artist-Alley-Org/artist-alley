#!/usr/bin/env bash
# scripts/ci/ephemeral-studio-b-tls.sh <cert-dir>: a throwaway CA + the two dogfood server certs for one CI run.
#
# Replaces the self-hosted runner's pre-provisioned /runner-tls bundle (#1514). Writes exactly the files
# scripts/dogfood/up.sh's "pre-existing certs" path expects, under the names it expects:
#
#   mkcert-rootCA.pem        the CA certificate (0644). Mounted read-only into app + app-b by the dogfood
#                            override, which adds it to Go's trust (SSL_CERT_DIR): app (studio-a) dials
#                            https://studio-b.local:9443 and app-b (studio-b) dials https://studio-a.local:8443,
#                            and each must verify this chain. The file keeps the mkcert name only because up.sh
#                            and the override look for that name; it is not produced by mkcert.
#   studio-b.local.pem       studio-b's leaf certificate (0644), SAN DNS:studio-b.local, served by nginx-b.
#   studio-b.local-key.pem   its private key (0600). Read by nginx-b's root master process.
#   studio-a.local.pem       studio-a's leaf certificate (0644), SAN DNS:studio-a.local, served by nginx-a:
#                            studio-a's https canonical origin, which the v0.12.0 handshake requires of both
#                            peers (#1592).
#   studio-a.local-key.pem   its private key (0600). Read by nginx-a's root master process.
#
# The CA private key is generated in a private temp dir and deleted on exit, so the CA can sign nothing
# beyond these two leaves. Every certificate expires after 2 days. Nothing is added to the runner's own
# trust store: pair.sh and the scenarios use `curl -k`, and Playwright sets ignoreHTTPSErrors, exactly as
# they did on the self-hosted runner, so trust on the runner side is unchanged.

set -euo pipefail

[ $# -eq 1 ] || { echo "usage: $0 <cert-dir>" >&2; exit 2; }
dir="$1"
mkdir -p "$dir"
for f in mkcert-rootCA.pem studio-b.local.pem studio-b.local-key.pem studio-a.local.pem studio-a.local-key.pem; do
    [ ! -e "${dir}/${f}" ] || { echo "::error::${dir}/${f} already exists; refusing to overwrite" >&2; exit 1; }
done

umask 077
work="$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/aa-ci-tls.XXXXXX")"
trap 'rm -rf -- "$work"' EXIT

# Self-contained configs, so the result does not depend on the distro's openssl.cnf defaults.
cat > "${work}/ca.cnf" <<'EOF'
[req]
distinguished_name = dn
prompt = no
x509_extensions = v3_ca
[dn]
CN = artist-alley CI ephemeral root (one run, key destroyed)
[v3_ca]
basicConstraints = critical, CA:TRUE, pathlen:0
keyUsage = critical, keyCertSign, cRLSign
subjectKeyIdentifier = hash
EOF
# leaf <host>: one server certificate for <host>, signed by the CA above and checked against it.
leaf() {
    local host="$1"
    cat > "${work}/${host}.cnf" <<EOF
[req]
distinguished_name = dn
prompt = no
[dn]
CN = ${host}
[v3_leaf]
basicConstraints = critical, CA:FALSE
keyUsage = critical, digitalSignature
extendedKeyUsage = serverAuth
subjectAltName = DNS:${host}
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid
EOF
    openssl req -new -config "${work}/${host}.cnf" -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
        -keyout "${work}/${host}.key" -out "${work}/${host}.csr" 2>/dev/null
    openssl x509 -req -in "${work}/${host}.csr" -CA "${work}/ca.pem" -CAkey "${work}/ca.key" \
        -set_serial "0x$(openssl rand -hex 16)" -sha256 -days 2 \
        -extfile "${work}/${host}.cnf" -extensions v3_leaf -out "${work}/${host}.pem" 2>/dev/null
    # Fail here, not at the first federation delivery, if the chain or the name is wrong.
    openssl verify -x509_strict -purpose sslserver -verify_hostname "${host}" \
        -CAfile "${work}/ca.pem" "${work}/${host}.pem" >/dev/null
}

openssl req -x509 -new -config "${work}/ca.cnf" -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
    -sha256 -days 2 -keyout "${work}/ca.key" -out "${work}/ca.pem" 2>/dev/null
leaf studio-b.local
leaf studio-a.local

install -m 0644 "${work}/ca.pem" "${dir}/mkcert-rootCA.pem"
for host in studio-b.local studio-a.local; do
    install -m 0644 "${work}/${host}.pem" "${dir}/${host}.pem"
    install -m 0600 "${work}/${host}.key" "${dir}/${host}-key.pem"
done
echo "ephemeral dogfood TLS written to ${dir} (CA key destroyed; leaves $(openssl x509 -in "${dir}/studio-b.local.pem" -noout -enddate))"
