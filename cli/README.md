# `esp-morpheus` — the ESP RainMaker Neo console client

Configure and test any ESP RainMaker Neo deployment end to end, with no device and no phone app.

**What it does**

- Signs users in
- Registers and destroys IoT nodes
- Calls the user-facing REST API
- Connects to MQTT as a user or as a simulated device
- Manages groups, sharing, mobile push platforms and Matter commissioning

**What it needs**

- **The deployment's outputs:** `rmng-outputs.json`, or the file or URL given with `--client-outputs`. Every deployment publishes this one file for the phone apps, the dashboard and this client.
- **AWS credentials, only for a few `admin` commands**, such as `admin test-data setup`. They change real AWS resources, so they refuse credentials for any account other than the deployment's. When present, any command also uses them once, to fetch a deployment's missing test config from S3 the first time that deployment is used on a machine.
- **An admin sign-in, for some other `admin` commands**, such as `admin platforms`.

It installs as a command and runs from any directory, against any deployment, with no checkout of this repository.

---

## 1. Install

```bash
pip install esp-morpheus
```

`user <id> node camera-stream` needs the heavy WebRTC stack (aiortc, OpenCV), shipped as an extra:

```bash
pip install 'esp-morpheus[camera]'
```

From a checkout, install it in place:

```bash
pip install -e ./cli
```

Needs Python 3.12 or later.

## 2. Point it at a deployment

The outputs are a JSON file keyed by stack name (`espuser-base`, `espuser-core`, `rmng-base`,
`rmng-core`, ...). Give `esp-morpheus` a path or a URL.

**A local file (default).** With no flag, `esp-morpheus` reads `rmng-outputs.json`. A relative path resolves against the repo root when run from anywhere inside a checkout (`MORPHEUS_REPO_ROOT` overrides the detected root), and against the working directory outside one. When that file does not exist, it uses Neo Public's published outputs.

```bash
esp-morpheus user someone@example.com
```

**A URL.** Point `--client-outputs` at a published outputs file, such as the per-region client-outputs in S3; it is fetched at startup. The bucket is always in `us-east-1`; the path names the deployment's region.

```bash
esp-morpheus --client-outputs https://rmng-public-assets-123456789012.s3.us-east-1.amazonaws.com/ap-south-1/rmng-client-outputs.json \
             user someone@example.com
```

`MORPHEUS_OUTPUTS` sets the same value, so a shell session can pick a deployment once.

## 3. Pick an identity

Every command runs as some identity.

### An account that already exists

Pass any account provisioned in the deployment.

```bash
esp-morpheus user someone@example.com            # prompts for the password
```

- `user` is the end-user API only: it signs in against the end-user pool. An admin account belongs to `esp-morpheus admin`.
- `--password` belongs to `user`, so it goes before the identity; everything after the identity is the subcommand.
- The password comes from `--password`, then `RMNG_PASSWORD`, then a prompt. Prefer the prompt or the env var: `--password` is visible to other processes and lands in shell history.
- `esp-morpheus` signs in before running anything, so a wrong password is reported at once, not by whichever command runs first. A typed password gets up to three tries; one from `--password` or `RMNG_PASSWORD` fails straight away with exit code 3, since a script cannot answer a prompt.
- Exception: `auth` provisions an account that may not exist yet, so it runs even when sign-in fails. For the same reason, the interactive prompt opens on a warning.

### Or seed test users and devices

To validate a scratch deployment quickly, `admin test-data setup` creates a known set of users and nodes from `test_config.json`: it registers every user and node, creates a default `Home` group per user, and associates nodes flagged with `associate_to`.

```bash
esp-morpheus admin test-data setup
```

- On a fresh install it also writes `test_config.json` from the packaged defaults, generating passwords and device certificates. The file holds secrets: never commit or share it.
- The seeded admin is marked `"admin": true`; that is how `esp-morpheus admin` finds it without naming one.
- `node_multi` and `node_switch` are associated with `test-user1@example.com`.

It needs AWS credentials for the deployment's account (Cognito for the admin, IoT for node
certificates, S3), from any source boto3 reads. The region comes from the outputs.

```bash
export AWS_PROFILE=<profile>        # or AWS_ACCESS_KEY_ID + AWS_SECRET_ACCESS_KEY
```

- "AWS account mismatch": the credentials are for a different account than the outputs name.
- A re-run reuses existing users, groups and certificates; "Node ... was not registered" means the node already exists.

The file is `~/.espressif/rainmaker-neo/morpheus/test_config.<account-id>-<region>.json`, one per deployment, inside
a checkout or not. `setup` keeps a copy in S3. Other commands read S3 only to fetch a missing file.

```bash
esp-morpheus user someone@example.com
esp-morpheus device node_rsa
```

`admin test-data destroy` removes them again: the seeded devices, their groups and any leftover `test-*` certificates, and nothing else in the deployment. `--dry-run` lists what it would delete.

### Or create the CI bot user

`admin bot-user create` creates an IAM user with AdministratorAccess for CI and writes its access keys to `bot-iam-user-credentials.json`, next to `test_config.json`. The name defaults to `bot`; another name is saved as `ci_bot_user` in `test_config.json`, so `delete` and `show` find it again.

```bash
esp-morpheus admin bot-user create      # or: esp-morpheus admin bot-user create rmng-ci
esp-morpheus admin bot-user show
esp-morpheus admin bot-user delete
```

One bot at a time:

- `create` refuses a new name until `delete` removes the current bot. There is a single credentials file, so a second bot would overwrite the first one's keys and leave it in IAM with a live admin key nothing tracks. A name IAM no longer has is stale and does not block `create`.
- A second `create` under the same name fails rather than invalidate the key CI is using. `create --rotate` replaces an existing user's keys; it is the way back when the credentials file is lost.

## 4. One command, or a prompt

Every command runs two ways. Name it on the command line and `esp-morpheus` runs it and exits:

```bash
esp-morpheus user someone@example.com group list
```

Name no subcommand and `esp-morpheus` opens a prompt bound to that identity, with the `esp-morpheus user someone@example.com` prefix implicit:

```
$ esp-morpheus user someone@example.com
User context: someone@example.com
Type help for commands, q to leave.
someone@example.com > group create My Home
someone@example.com > api get v1/user/nodes
someone@example.com > q
```

- Tab completes the command tree.
- `help` lists the commands; `help <command>` prints its full help. Both come from the tree the dispatcher uses, so neither can drift.
- A bad command, a failed call or `Ctrl-C` returns you to the prompt; `q`, `quit` or `Ctrl-D` leaves.

## 5. The command tree

```
esp-morpheus [--client-outputs SRC] [--json] [--raw] [-v]
  user [--password PW] <identity> [SUBCOMMAND...]             # no subcommand -> prompt
      auth  connect  subscribe  publish  read-shadow  upload-file
      custom-data            get | update | clear
      api                    get | post | put | patch | delete
      group                  create | list | rename | add-capabilities | share | users
      group custom-data      get | update | clear
      group subgroup         create | rename | add-node | remove-node | share
      group subgroup custom-data  get | update | clear
      node                   assoc | remove | claim
      matter                 initiate | verify | confirm | get-noc
      sharing                received | sent | accept | reject | withdraw
      push                   register-ios | register-android | register
  device <node> [SUBCOMMAND...]                               # no subcommand -> prompt
      connect  shadow-connect  subscribe  publish  to-cloud  group-info
      set-node-config  direct-notify
  admin [IDENTITY] [--password PW] [SUBCOMMAND...]            # no subcommand -> prompt
      integrations           alexa | gva | smartthings
      platforms              register-ios | register-android | list
                             update-ios | update-android | delete
      clients                list | show <id> | create <id> | update <id> | apply <file>
                             delete <id>
      providers              list | show <name> | add <name> | update <name> | delete <name>
      nodes                  register | bulk-register | bulk-status
      iot-event-mode         get | set
      claiming               enable
      claiming quota-overrides  list | show <user_id> | create <max_nodes> | update <user_id> <max_nodes>
                             delete <user_id>
      ses                    setup-sender | request-production
      sns                    request-production
      test-data              setup | destroy
                             gen-device <name> <rsa|ec> [--stdout] [--force]
      bot-user               create [NAME] [--rotate] | delete [NAME] | show
      sidewalk-sim <name>    [--init [--config FILE] [--mac MAC]]  # no --init -> prompt
                             send | status
      guide                  alexa | gva | smartthings | ios | android
  app-sim [--password PW] <identity>
      list  select  stats  update  update-group  update-subgroup  prov  sidewalk-prov
      schedule               set | get | delete
      automation             create | add-trigger | add-action | complete
                             list | get | delete
  device-sim <node>
      update-params  update-tags
```

There are **two layers**:

- `user` and `device` are the raw operations: one user-side or device-side call at a time.
- `app-sim` and `device-sim` sit on top and run the sequence of raw operations a real phone app or a real node performs.

`admin` is the third tree, and the only privileged one: everything that needs AWS credentials or the admin API is under it, so the rest of `esp-morpheus` reaches only what an ordinary account reaches. `guide` and `test-data gen-device` need neither, but sit there because each one's other half is an admin command: `guide` prints the console side of a setup, and the node `gen-device` writes is inert until `test-data setup` registers it.

### `user` — the user API and a user's MQTT session

```
auth                                       # authenticate and register the user
group list                                 # groups, with their nodes and subgroup ids
group create My Home                       # create a group
group create --matter My Home              # create it as a Matter fabric
node assoc node_rsa <group_id>             # associate a device into a group
node camera-stream <node_id> --stats-only  # view a camera's live video over KVS WebRTC
node camera-stream <node_id> --local       # the same, signaled over the node's Local Control on the LAN
api get v1/user/nodes                      # raw GET against the user API
connect                                    # assume role, then connect to MQTT
subscribe node_rsa params local            # subscribe to a node's named shadows
push register-ios com.app.id <token>       # register a push endpoint
sharing received                           # shares sent to me
sharing sent <group_id> --sent-by me       # shares my group sent that I sent
sharing withdraw <group_id> <request_id>   # take back a pending invite
group users <group_id>                     # a group's users and their access
group custom-data update <group_id> --file custom_data.json   # write custom data keys
group subgroup custom-data get <group_id> <subgroup_id>      # a subgroup's custom data
custom-data update --file user_custom_data.json              # write this user's own custom data keys
```

`src/esp_morpheus/data/examples/` has an example file for each `--file` above.

`node camera-stream --local` signals over the camera's Local Control service instead of KVS, so signaling stays on the LAN:

- The PoP and the Security 2 username come from the node's reported params, so the command does not ask for them. `--pop` overrides the PoP.
- The node is found by mDNS (`_esp_rmaker_ctrl._tcp`), else as `<node_id>.local:8080`. `--host` and `--port` override it; a split-mode camera listens on 62080.
- `--auto` tries the local path first and falls back to KVS signaling.
- The session uses esp_prov's Security 0, 1 or 2, fetched on first use like `app-sim prov`; set `ESP_PROV_PATH` to use a local copy.

`api <get|post|put|patch|delete> <path> ['<json>']` calls any end-user endpoint in the [REST API reference](https://api.docs.neo.rainmaker.espressif.com/http/), signed with the user's credentials: take the method and the path from the endpoint, without the leading `/`. Admin-only endpoints answer 403, because `user` signs in as an end user.

### `admin` — deployment-wide operations

Its commands split in two:

- `integrations`, `platforms`, `clients`, `nodes`, `iot-event-mode` and `claiming` call the admin API, which returns 403 for a regular user, so they need an admin identity. Name one before the command; without it, `esp-morpheus` uses the admin `test_config.json` flags.
- `ses`, `sns`, `providers`, `test-data`, `bot-user` and `sidewalk-sim` call AWS directly and need no identity, only credentials for the account the outputs name. `sidewalk-sim --init` needs neither: it only writes the simulated device's local state.

```bash
esp-morpheus admin platforms list
esp-morpheus admin admin@example.com platforms list
esp-morpheus admin                             # a prompt over the same tree
```

`clients` and `providers` are ESP User's sign-in configuration: the OAuth clients that may sign
people in, and the identity providers the sign-in page offers. `clients update` and `providers
update` change only the fields they are given; every other field is kept. `clients apply` registers
every client in a JSON file, by the API's field names, and replaces whole any client already registered:
a field the file leaves out is cleared, except `application_type` and `allow_sign_up`, which keep their stored value. It refuses a field the API does not take, before writing anything. `src/esp_morpheus/data/examples/oauth_clients.example.json` shows the format, with one public app and one confidential client: copy it and replace every `example` value.
`clients update --clear` (repeatable: `redirect-uri`, `post-logout-redirect-uri`, `grant`, `scope`, `resource`, `provider`, `default-resource`, `logo`) empties a list or drops the default resource or logo; the name cannot be cleared.
A client needs at least one `--resource` to get a token, and `--default-resource` for a sign-in that names none. `--application-type native` is for an app on a device: it must be public and redirect to its own scheme or a loopback address. `--logo FILE` is a PNG, JPEG or WebP of at most 4 KiB shown on the consent screen, and `--no-sign-up` hides account creation on the client's sign-in page.

```bash
esp-morpheus admin clients list
esp-morpheus admin clients show mcp-oauth-client --secrets
esp-morpheus admin clients create esp-test-1-web --type public --name "ESP Test 1" --first-party \
    --redirect-uri http://localhost:5183/callback --grant authorization_code --grant refresh_token \
    --scope openid --scope email --resource <neo-api-url> --default-resource <neo-api-url>
esp-morpheus admin clients update esp-test-1-web --redirect-uri http://localhost:5183/callback
esp-morpheus admin clients apply clients.json
esp-morpheus admin providers list
esp-morpheus admin providers show google --secrets
esp-morpheus admin providers add google --issuer https://accounts.google.com --client-id <id> \
    --client-secret-file google-secret.txt --display-name Google
esp-morpheus admin providers update google --disable
```

A provider row has these fields, each an option of `providers add` and `providers update`; every URL must be an absolute `https` URL, and a bad value is refused before anything is written:

| Option | Row field | Meaning |
| --- | --- | --- |
| `--issuer`, `--client-id`, `--client-secret-file` | `issuer`, `client_id`, `client_secret` | The OIDC issuer and our client at it; the secret is read from a file |
| `--scope` (repeatable) | `scopes` | Scopes requested from the provider; on `update`, the given ones replace the list |
| `--type` | `type` | `oidc` (the default) for a button to the provider's own page, which `add` needs `--issuer` and `--client-id` for; `otp` for a one-time code on the OTP add-on's sign-in page, which `add` takes only `--display-name` and `--disabled` for |
| `--password-verifier` | `password_verifier` | Only on an `oidc` row: `cognito` makes ESP User's own sign-in page take the password and the pool check it with the row's client id and secret; unset, the provider's own page takes it |
| `--display-name`, `--logo FILE` | `display_name`, `logo` | The button's label, and a PNG, JPEG or WebP of at most 4 KiB stored as a `data:` URI and shown on the button. A provider named `google`, `apple` or `github` always gets that brand's own button, so its logo is not shown |
| `--authorize-url`, `--token-url`, `--jwks-url` | same | Pins for an `oidc` provider; unset, each is discovered from the issuer |
| `--userinfo-url` | `userinfo_url` | Stored on the row; ESP User does not call it today |
| `--token-endpoint-auth` | `token_endpoint_auth` | How an `oidc` provider's token endpoint takes our secret: `client_secret_basic` (the default when unset) or `client_secret_post` |
| `--attribute-map OUR=UPSTREAM` (repeatable) | `attribute_mapping` | Which upstream claim fills one of our claims; the given pairs replace the whole map. `OUR` is `sub`, `external_sub`, `email`, `email_verified`, `phone_number`, `phone_verified`, `name`, `given_name`, `family_name`, `locale`, `picture`, `auth_time` or `acr`. Mapping `sub` trusts a claim a pool user may be able to write: read `src/espuser/docs/specs/federation.md`, "Attribute mapping", first |
| `--session-max-ttl SECONDS` | `session_max_ttl_seconds` | Cap on a session an `oidc` provider opened, 1 to 31536000 (a year), which can only shorten the deployment-wide cap |
| `--end-session-url`, `--end-session-redirect-param` | same | Where sign-out sends an `oidc` provider's browser to end its own session, and the query parameter that carries our return address (`post_logout_redirect_uri` when unset; it needs an end session URL) |
| `--cognito-domain URL` | fills the two above | For an `oidc` row on a Cognito hosted UI, `URL` being just `https://<domain>`: sets the end session URL to `<URL>/logout?client_id=<client id>` and the parameter to `logout_uri`, unless you give them |

`providers update` also takes `--enable` or `--disable`. `--clear FIELD` (repeatable) removes an optional field from the row: `display-name`, `logo`, `authorize-url`, `token-url`, `userinfo-url`, `jwks-url`, `token-endpoint-auth`, `attribute-map`, `session-max-ttl`, `end-session-url`, `end-session-redirect-param`, `password-verifier` or `client-secret`. `providers show` prints the whole row with the secret masked unless `--secrets` is given.

To add a Cognito pool that signs out through its own hosted UI:

```bash
esp-morpheus admin providers add partner-pool --issuer https://cognito-idp.<region>.amazonaws.com/<pool-id> \
    --client-id <app-client-id> --client-secret-file partner-secret.txt --display-name "Partner" \
    --cognito-domain https://<pool-domain>.auth.<region>.amazoncognito.com
```

The pool's app client must list `<EspUserApiUrl>/oauth2/federation/callback` among its callback URLs and `<EspUserApiUrl>/oauth2/federation/logout/callback` among its sign-out URLs.

A client file holds one client, or several under `clients`:

```json
{"clients": [{"client_id": "esp-test-1-web", "client_type": "public", "client_name": "ESP Test 1",
              "redirect_uris": ["http://localhost:5183/callback"], "grant_types": ["authorization_code", "refresh_token"],
              "scopes": ["openid", "email"], "allowed_resources": ["<neo-api-url>"],
              "default_resource": "<neo-api-url>", "first_party": true}]}
```

```
platforms register-ios key.p8 <key_id> <team_id> <bundle_id> --sandbox
platforms register-android service-account.json
integrations alexa setup-auto
integrations smartthings setup st-config.json
nodes bulk-register nodes.csv --tags created_by:ci
iot-event-mode set sqs
claiming enable
claiming quota-overrides create 5 --user-name someone@example.com
ses setup-sender otp@company.com           # SES mails a link; the owner opens it
ses setup-sender --mailpit                  # mint a test address and open the link for you
test-data setup
bot-user create
sidewalk-sim light1 --init                 # an unprovisioned Sidewalk device; app-sim sidewalk-prov provisions it
sidewalk-sim light1                        # its prompt: send {"Light":{"Power":true}}, locate 11.11 22.22 560, status
```

### `device` — a physical node

Acts as a node using the certificate and key from `nodes[]`, over MQTT/TLS.

```
connect                                    # connect and subscribe to from_cloud
group-info                                 # the node's group and subgroup ids
publish params {"Light":{"power":true}}    # update a named shadow
to-cloud {"temp":25}                       # publish to the node-to-cloud topic
direct-notify --file notification.json
set-node-config node_config.json
```

### `device-sim <thing_name>` — the device simulator

A node that publishes params and tags. Unlike `app-sim`, it needs a `test_config.json` entry, since a node authenticates with a certificate and key, which cannot be typed at a prompt. The entry also needs `node_cfg` and `node_tags`; only `node_multi` and `node_switch` qualify in the default config.

```
update-params {"Colour Light":{"Power":true}}
update-tags {"location":"hall"}
```

It connects with the node's certificate and needs no AWS credentials. To control it from the phone app:

- Sign in as the node's `associate_to` user (`test-user1@example.com` for `node_multi`); the password is in `test_config.json`. There is no QR to scan: the simulator has no BLE, and `test-data setup` already associated it.
- Or, to use your own account, share the group and accept in the app:

```bash
esp-morpheus user test-user1@example.com group list
esp-morpheus user test-user1@example.com group share <group_id> primary --username <your-email>
```

App changes print in the device-sim terminal; `update-params` sends changes back.

### `app-sim <identity>` — the app simulator

The mobile app for a user: groups, automations, schedules and BLE provisioning. It resolves and checks IDENTITY exactly as `esp-morpheus user` does, prompting for a password, so it drives any account in the deployment, not only those in `test_config.json`.

```
list                                       # the user's groups
select <group_id>                          # choose the active home
update <node_id> {"Light":{"power":true}}
automation create Evening lights
schedule get <node_id>
prov                                       # BLE provisioning
sidewalk-prov light1                       # provision the Sidewalk simulator light1 into the selected group
```

## 6. Output

By default a command prints a curated view of its result. Two flags change that:

| Flag | Effect |
| --------- | ------------------------------------------------------------------------ |
| `--raw` | Print each payload as JSON: what the API returned, not just the fields the command shows. |
| `--json` | The same JSON, alone on stdout; every message goes to stderr. |
| `-v` | Add the API request trace, printed verbatim. |

The request trace is off by default and prints bodies verbatim, so a token can be decoded and its claims checked. It therefore shows real credentials (`POST /v1/user/credentials` answers with a live secret key and session token): redirect it, don't paste it around.

## 7. Scripting

With `--json`, a command pipes straight into `jq`:

```bash
esp-morpheus --json user someone@example.com api get v1/user/nodes | jq -e '.nodes'
```

A script can branch on the exit code without parsing text:

| Code | Meaning |
| ---- | ------------------------------------------------ |
| 0 | Success |
| 1 | The command ran and failed |
| 2 | Usage error: an unknown command or a bad argument |
| 3 | Authentication or authorisation failed |

## 8. Where state lives

Inside a checkout, `esp-morpheus` keeps using the existing `cli/.*.command_history` and `.sim/`. Installed, it uses XDG directories and writes nothing to the working directory.

| What | In a checkout | Installed |
| ------------------- | -------------------------- | --------------------------------- |
| `test_config.<account-id>-<region>.json` | `~/.espressif/rainmaker-neo/morpheus/` | `~/.espressif/rainmaker-neo/morpheus/` |
| Command history | `cli/.<context>.command_history` | `~/.cache/morpheus/` |
| Simulator caches | `.sim/<name>/` | `~/.cache/morpheus/sim/<name>/` |
| Vendored `esp_prov` | `.vendor/` | `~/.cache/morpheus/vendor/` |

`MORPHEUS_CONFIG_DIR` and `MORPHEUS_CACHE_DIR` override the directories.

## 9. The Python SDK

The same distribution ships the SDK the CLI is built on, so a test or a script can drive a deployment directly:

```python
from esp_morpheus.sdk.user import User
from esp_morpheus.outputs import RmngSettings
```

In a clone of this repo, `py_sdk.test_user` and the other pre-rename paths still work and name the same modules, with no install: `py_sdk/__init__.py` finds `cli/src` itself.
