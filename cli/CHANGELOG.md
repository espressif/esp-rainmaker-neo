# Changelog

## 1.1.0

- `admin clients` lists, shows, creates, updates and deletes ESP User's OAuth clients; `admin clients apply <file>` registers or replaces every client in a file and refuses unknown fields before writing anything. Secrets show only with `--secrets`.
- `admin providers` lists, shows, adds and updates sign-in providers: `--type oidc` (a button to the provider), and `--password-verifier cognito` to take the password on ESP User's own sign-in page.
- `user <id> node camera-stream --local` streams a camera's live video over the local network through the node's Local Control service, with no cloud signalling; `--auto` falls back to the cloud when the node is not reachable locally. `--host`, `--port` and `--pop` skip the lookups.
- `sharing sent <group_id>` lists a group's pending sharing requests (`--sent-by me` for only yours), and `group users <group_id>` lists a group's users and their access (`--subgroup` for one subgroup).
- `admin integrations alexa setup-auto` has the deployment create and configure the skill, and waits until it is ready.
- `app-sim prov` selects only the group, not every group's shadows, and prints only the provisioned node's shadow updates; `--group` picks the group. Other shadow dumps and stats print only with `-v`.
- Test device cleanup on macOS removes the device's private key from the keychain along with its certificate; it used to leave the key behind.
- The [command reference](https://api.docs.neo.rainmaker.espressif.com/cli/) is published with the API docs.

### Before you upgrade

- `sharing list` is now `sharing received`. Update any scripts that call it.
- Signs in with the Home app client of a RainMaker Neo 0.9.0 deployment (`rainmaker-neo-home-app-client`). Upgrade the deployment first.
- The `camera` extra now also installs `zeroconf`: reinstall with `pip install 'esp-morpheus[camera]'`.

## 1.0.0

- Test configs are kept per deployment in `~/.espressif/rainmaker-neo/morpheus/test_config.<account-id>-<region>.json`, for a checkout and an installed copy alike, so switching deployments never mixes up their users.
- `admin test-data setup` keeps a copy in a private S3 bucket in the deployment's account (`rmng-test-config-<account-id>-<region>-an`), so a lost file is fetched back instead of regenerated with passwords the existing users do not have.
- Any command fetches a deployment's missing test config from S3 once when AWS credentials are present, and runs without it otherwise.
- Every command refuses a test config stamped for another account or region.

### Before you upgrade

- `MORPHEUS_CONFIG` is removed. Use `MORPHEUS_CONFIG_DIR` to move the folder instead.
- `cli/test_config.json` and `~/.config/morpheus/test_config.json` are no longer read. Run `esp-morpheus admin test-data setup` once per deployment to fetch or create the new file.

## 0.9.0

- Initial release: `morpheus` console client and the `esp_morpheus` SDK.
- `user`, `device`, `admin`, `app-sim` and `device-sim` command trees, each usable as a one-shot command or an interactive prompt.
- Camera streaming over KVS WebRTC ships as the optional `camera` extra: `pip install 'esp-morpheus[camera]'`.
