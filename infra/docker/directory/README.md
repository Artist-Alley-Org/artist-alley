# aa-directory container

This directory packages the reference federation directory server,
`app/cmd/aa-directory` (protocol: `docs/spec/federation-directory/v1.md`), as
one container for a self-hosted deployment. It covers building, configuring,
starting, checking, stopping and backing up the service. It does not choose a
public hostname or configure DNS, a tunnel or a reverse proxy; those are
deployment decisions made separately.

What the service does: it publishes its operator identity at `/v1/operator`,
serves a signed listing of registered Artist Alley servers at `/v1/listing`,
and lets a server register after proving it controls its domain with a DNS
TXT record (`/v1/challenge`, then `/v1/register`).

## Files

| File | Purpose |
|---|---|
| `Dockerfile` | Builds the image from the repository root: a static `aa-directory` binary on debian-slim, run by an unprivileged user under tini. |
| `docker-compose.yml` | One service, `directory`, configured entirely from environment variables. |

## Configuration

All values come from the environment. Keep them in an env file outside the
repository and pass it with `--env-file`.

| Variable | Required | Default | Meaning |
|---|---|---|---|
| `AA_DIRECTORY_OPERATOR_URL` | yes | none | The directory's canonical public **HTTPS origin**, for example `https://directory.example.org`, with no path or trailing slash. It is published in `/v1/operator` and in every listing, and its host is part of the TXT record value registrants must publish. Set the final value before the first registration; changing it later invalidates pending challenges. |
| `AA_DIRECTORY_OPERATOR_NAME` | yes | none | Human-readable operator name. |
| `AA_DIRECTORY_DATA_DIR` | yes | none | Absolute host path of the persistent data directory. |
| `AA_DIRECTORY_CONTACT` | no | empty | Operator contact (email or URL), published in `/v1/operator`. |
| `AA_DIRECTORY_UID` / `AA_DIRECTORY_GID` | no | `1000` | UID and GID of the runtime user, baked in at build time. Set them to the owner of the data directory. |
| `AA_DIRECTORY_BIND` | no | `127.0.0.1` | Host address the listener is published on. Leave it on loopback unless the proxy or tunnel cannot reach loopback. |
| `AA_DIRECTORY_PORT` | no | `8090` | Host port. |
| `AA_DIRECTORY_CHALLENGE_TTL` | no | `1h` | How long a DNS-TXT challenge stays valid. |
| `AA_DIRECTORY_VERSION` | no | `dev` | Image tag and the version the binary reports. |
| `AA_DIRECTORY_PROJECT` | no | `aa-directory` | Compose project name. |

Example env file (every value here is a placeholder; replace them all):

```sh
AA_DIRECTORY_OPERATOR_URL=https://directory.example.org
AA_DIRECTORY_OPERATOR_NAME=Example directory
AA_DIRECTORY_CONTACT=ops@example.org
AA_DIRECTORY_DATA_DIR=/srv/example/aa-directory
AA_DIRECTORY_UID=1000
AA_DIRECTORY_GID=1000
```

DNS-TXT verification is always on. The deployment has no setting to bypass
it; the binary's `--dev-skip-dns` flag is for local development only and is
not passed anywhere in these files.

## Data directory

The data directory holds everything the directory needs to keep its
identity and its listings:

| File | Contents |
|---|---|
| `operator.priv` | The Ed25519 signing key (mode 0600). Every subscriber pins the matching public key. |
| `operator.pub` | The public key. |
| `auth-token` | The bearer token for `DELETE /v1/listings/{instance_url}` (mode 0600). |
| `store.json` | Listings and pending challenges, rewritten atomically on each change. |

On first start the server creates any missing file. It logs the operator
fingerprint and the token's path, never the token itself.

### Shell variables for the commands below

The filesystem commands in this file use these shell variables. Compose's
`--env-file` does not set them in your shell, so set them yourself, with
absolute paths and the same values as in the env file:

```sh
ENV_FILE='/srv/example/aa-directory.env'          # the env file above, outside Git
DATA_DIR='/srv/example/aa-directory'              # same value as AA_DIRECTORY_DATA_DIR
DIR_UID='1000'                                    # same value as AA_DIRECTORY_UID
DIR_GID='1000'                                    # same value as AA_DIRECTORY_GID
BACKUP_DIR='/srv/example/aa-directory-backups'    # private, outside any Git checkout
```

Create the directory before the first start, owned by the runtime user and
private to it. Put it on persistent storage that survives a reboot:

```sh
sudo install -d -m 0700 -o "$DIR_UID" -g "$DIR_GID" "$DATA_DIR"
```

The directory must exist before `up`: the compose file sets
`create_host_path: false`, so a missing or mistyped path stops the start with
an error instead of Docker creating an empty directory (which would give the
directory a new signing key and a new identity). This is enforced by a
standard Linux Docker engine, such as a server's; Docker Desktop creates
missing bind paths itself, so do not rely on the check there.

The container's root filesystem is read-only; the data directory is the only
writable path.

## Build and start

From this directory:

```sh
docker compose --env-file "$ENV_FILE" build
docker compose --env-file "$ENV_FILE" up -d
docker compose --env-file "$ENV_FILE" ps        # wait for "healthy"
```

To check the configuration without starting anything:

```sh
docker compose --env-file "$ENV_FILE" config
```

## Verify

```sh
curl -fsS http://127.0.0.1:8090/healthz
curl -fsS http://127.0.0.1:8090/v1/operator
curl -fsS http://127.0.0.1:8090/v1/listing
```

- `/v1/operator` shows `spec_version` `aa-directory/v1`, the configured
  `operator_url`, and a `fingerprint`. Record the fingerprint: subscribers see
  it when they subscribe and should compare it out of band.
- `/v1/listing` is signed with the operator key. With no registrations its
  `entries` is `null`.
- The startup log (`docker compose logs directory`) shows `dev_skip_dns: false`
  and the same fingerprint.

The listing signature can be checked with OpenSSL 3. The signature covers the
canonical JSON of `entries`; for an empty listing the server returns
`"entries": null`, and the signed bytes are exactly `null`:

Run it in a fresh temporary directory, not in the repository:

```sh
cd "$(mktemp -d)"
curl -fsS http://127.0.0.1:8090/v1/listing > listing.json
python3 -c 'import json;d=json.load(open("listing.json"))["directory"];open("pub.pem","w").write(d["public_key_pem"])'
python3 -c 'import json,base64;d=json.load(open("listing.json"))["directory"];open("sig.bin","wb").write(base64.b64decode(d["signature"]))'
python3 -c 'import json;e=json.load(open("listing.json"))["entries"];assert e is None, "not empty";open("entries.bin","w").write("null")'
openssl pkeyutl -verify -pubin -inkey pub.pem -rawin -in entries.bin -sigfile sig.bin
```

The application side checks the same signature when an Artist Alley admin
subscribes and polls.

## Stop and restart

```sh
docker compose --env-file "$ENV_FILE" stop     # stop, keep the container
docker compose --env-file "$ENV_FILE" down     # remove the container and network
```

Neither touches the data directory. Starting again (`up -d`) reuses the same
key, token and listings, so the fingerprint stays the same.

## Backup and restore

A backup contains the signing key and the auth token, so it is as sensitive
as the key itself. Write it only to `BACKUP_DIR`: an absolute path, in a
private (0700) directory the operator controls, outside any Git checkout. The
archive is created with mode 0600 (`umask 077`), never readable by others even
briefly. Back up with the service stopped so `store.json` is not mid-write:

```sh
sudo install -d -m 0700 "$BACKUP_DIR"
BACKUP="$BACKUP_DIR/aa-directory-$(date -u +%Y%m%dT%H%M%SZ).tgz"
docker compose --env-file "$ENV_FILE" stop
sudo sh -c 'umask 077 && tar -C "$(dirname "$1")" -czf "$2" "$(basename "$1")"' sh "$DATA_DIR" "$BACKUP"
docker compose --env-file "$ENV_FILE" start
sudo ls -l "$BACKUP"                            # expect -rw------- root root
```

To restore a backup, stop the service, move the current data directory aside
(not deleted, until the restore is checked), unpack the archive in its place,
and give it back to the runtime user:

```sh
BACKUP="$BACKUP_DIR/aa-directory-YYYYMMDDTHHMMSSZ.tgz"   # the archive to restore
docker compose --env-file "$ENV_FILE" stop
sudo mv "$DATA_DIR" "$DATA_DIR.before-restore-$(date -u +%Y%m%dT%H%M%SZ)"
sudo sh -c 'umask 077 && tar -C "$(dirname "$1")" -xzf "$2"' sh "$DATA_DIR" "$BACKUP"
sudo chown -R "$DIR_UID:$DIR_GID" "$DATA_DIR"
sudo chmod 0700 "$DATA_DIR"
docker compose --env-file "$ENV_FILE" start
```

Then check `/v1/operator` shows the fingerprint recorded before. The moved-aside
directory holds a key too: keep it private, and remove it once the restore is
verified.

Recovery:

- **`operator.priv` lost:** the server generates a new key on the next start.
  That is a new directory identity: every subscriber pinned the old
  fingerprint and its listing checks will fail until it unsubscribes and
  subscribes again. Restore the key from backup instead whenever possible.
- **`auth-token` lost or exposed:** stop the service, delete the file and start
  it again; a new token is generated. Nothing else depends on it.
- **`store.json` lost:** the identity is unchanged, but all listings and pending
  challenges are gone; listed servers must register again.

## Behind an existing tunnel or reverse proxy

The service speaks plain HTTP on the published port and expects HTTPS to be
terminated in front of it, at the host named in `AA_DIRECTORY_OPERATOR_URL`:

1. Choose and approve the public hostname first, then set
   `AA_DIRECTORY_OPERATOR_URL` to exactly `https://` plus that hostname. Do not
   reuse hostnames from examples or old documents.
2. Point the existing tunnel's (or proxy's) route for that hostname at the
   published listener: `http://127.0.0.1:8090` when the tunnel runs on the host
   network. If it runs in a container that cannot reach the host's loopback,
   set `AA_DIRECTORY_BIND` to an address it can reach, and keep that address
   off any public interface.
3. Check through the public URL: `/healthz`, then `/v1/operator` shows the same
   `operator_url` and fingerprint as the local check.
4. Only then let servers subscribe or register.

## Scope

These files prepare a deployment. They do not run one, choose the official
hostname, create DNS records or tunnel routes, or publish an image.
