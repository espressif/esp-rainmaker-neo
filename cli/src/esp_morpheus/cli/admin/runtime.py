# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""`esp-morpheus admin iot-event-mode ...` and `admin claiming ...` — runtime configuration."""

import click

from .. import output
from ..context import pass_user


@click.group('iot-event-mode')
def iot_event_mode():
    """Read and set the IoT rule action mode."""


def _emit_mode(result, action):
    if isinstance(result, dict):
        output.emit_json(result)
        return
    status = getattr(result, 'status_code', 'unknown')
    detail = getattr(result, 'text', '')
    output.fail(f"Failed to {action} iot-event-mode (status {status}){f': {detail}' if detail else ''}")


@iot_event_mode.command('get')
@pass_user
def get_event_mode(user):
    """Show the mode of node_offline_rule and device_to_cloud_rule."""
    _emit_mode(user.admin_get_iot_event_mode(), 'get')


@iot_event_mode.command('set')
@click.argument('mode', type=click.Choice(['direct', 'sqs']))
@pass_user
def set_event_mode(user, mode):
    """Set both rules to MODE. They switch together."""
    _emit_mode(user.admin_put_iot_event_mode(mode), 'set')


@click.group('claiming')
def claiming():
    """Assisted claiming."""


@claiming.command('enable')
@click.option('--config', 'config_file', type=click.Path(exists=True, dir_okay=False),
              help='Claiming configuration JSON. Every field is optional.')
@pass_user
def enable_claiming(user, config_file):
    """Store the claiming configuration and mint the CA.

    The claim stacks stand up the CA key and API but leave claiming off: it is on only once a mode
    is configured and the CA is minted. Idempotent — re-running reports the existing CA unchanged.
    """
    config = output.read_json_file(config_file, 'claiming config') if config_file else {}
    # Enabling means the runtime must have a mode, so default it.
    config.setdefault('mode', 'user_authenticated')

    output.emit_response(user.claim_admin_set_config(config),
                         f"Claiming configuration stored (mode={config['mode']})")

    response = user.claim_admin_mint_ca()
    if response.status_code not in (200, 201):
        output.fail(f"Failed to mint the claiming CA (status {response.status_code}): "
                    f"{response.text}")
    body = response.json()
    if response.status_code == 201:
        output.ok(f"Minted the claiming CA (CN={body.get('common_name')}). Claiming is enabled.")
    else:
        output.ok('The claiming CA is already present; claiming is already enabled.')
    if body.get('ca_certificate'):
        output.plain(body['ca_certificate'])


@claiming.group('quota-overrides')
def quota_overrides():
    """Per-user claim quota overrides."""


@quota_overrides.command('list')
@pass_user
def list_quota_overrides(user):
    """List every user held to their own claim quota."""
    entries, start_key = [], None
    while True:
        response = user.claim_admin_list_quota_overrides(start_key=start_key)
        if response.status_code != 200:
            output.fail_response('list the claim quota overrides', response)
        body = response.json()
        entries.extend(body.get('overrides') or [])
        start_key = body.get('next_key')
        if not start_key:
            break
    columns = ['user_id', 'user_name', 'max_nodes', 'updated_at']
    output.emit_table(columns, [[output.cell(entry.get(column)) for column in columns] for entry in entries])


@quota_overrides.command('show')
@click.argument('user_id')
@pass_user
def show_quota_override(user, user_id):
    """Show USER_ID's override."""
    response = user.claim_admin_get_quota_override(user_id)
    if response.status_code != 200:
        output.fail_response(f"read the claim quota override of {user_id}", response)
    output.emit_kv(f"Claim quota override of {user_id}", response.json())


@quota_overrides.command('create')
@click.argument('max_nodes', type=click.IntRange(min=0, max=10000))
@click.option('--user-id', help='The user to hold to MAX_NODES.')
@click.option('--user-name', help='The email or phone the user signs in with, in place of --user-id.')
@pass_user
def create_quota_override(user, max_nodes, user_id, user_name):
    """Hold one user to MAX_NODES claimed nodes in place of the default quota. 0 stops them claiming."""
    if (user_id is None) == (user_name is None):
        raise click.UsageError('Give exactly one of --user-id and --user-name.')
    output.emit_response(user.claim_admin_create_quota_override(max_nodes, user_id=user_id, user_name=user_name),
                         f"Set the claim quota of {user_id or user_name} to {max_nodes}")


@quota_overrides.command('update')
@click.argument('user_id')
@click.argument('max_nodes', type=click.IntRange(min=0, max=10000))
@pass_user
def update_quota_override(user, user_id, max_nodes):
    """Change USER_ID's existing override to MAX_NODES."""
    output.emit_response(user.claim_admin_update_quota_override(user_id, max_nodes),
                         f"Set the claim quota of {user_id} to {max_nodes}")


@quota_overrides.command('delete')
@click.argument('user_id')
@pass_user
def delete_quota_override(user, user_id):
    """Return USER_ID to the default quota."""
    output.emit_response(user.claim_admin_delete_quota_override(user_id),
                         f"Returned {user_id} to the default claim quota")
