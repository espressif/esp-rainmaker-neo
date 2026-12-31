# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""`esp-morpheus user <id> node ...` — associate, dissociate and claim nodes."""

import click

from ..sdk.group import Group
from ..sdk.keys import KEY_TYPES
from . import output
from .context import Session, pass_user


@click.group('node')
def node():
    """Associate and claim nodes."""


@node.command('assoc')
@click.argument('device_id')
@click.argument('group_id')
@click.pass_context
def assoc(ctx, device_id, group_id):
    """Associate DEVICE_ID with GROUP_ID.

    For a Matter node use `matter initiate` instead.
    """
    session = ctx.find_object(Session)
    device = session.get_node(device_id)
    error = session.user.do_user_node_assoc(device, group_id)
    if error:
        output.fail(f"Association failed: {error}")
    output.ok(f"Associated {device.node_thing_name} with group {group_id}")


@node.command('remove')
@click.argument('device_id')
@click.argument('group_id')
@click.pass_context
def remove(ctx, device_id, group_id):
    """Remove DEVICE_ID from GROUP_ID."""
    session = ctx.find_object(Session)
    device = session.get_node(device_id)
    Group(session.user).remove_node_from_group(group_id, device.node_thing_name)
    output.ok(f"Removed {device.node_thing_name} from group {group_id}")


@node.command('claim')
@click.argument('mac_addr', required=False)
@click.option('--service', 'services', multiple=True,
              help='AWS service the certificate may use (s3, kvs). Repeat for several.')
@click.option('--role', 'roles', multiple=True,
              help='Role the node serves (bridge, controller). Repeat for several.')
@click.option('--out-dir', type=click.Path(file_okay=False), default='.', show_default=True,
              help='Where to write the issued certificate, key and CA.')
@click.option('--key-type', type=click.Choice(KEY_TYPES), default='ec', show_default=True,
              help='The device key to generate: ec (P-256), ec521 (P-521), rsa (2048) or rsa3072.')
@pass_user
def claim(user, mac_addr, services, roles, out_dir, key_type):
    """Run an assisted claim for MAC_ADDR, generating one when it is omitted.

    Writes <node_id>.crt, <node_id>.key and <node_id>-ca.crt so a device can use them.
    """
    import os

    try:
        result = user.claim(mac_addr, services=list(services) or None, roles=list(roles) or None, key_type=key_type)
    except RuntimeError as e:
        output.fail(f"Claim failed: {e}")

    node_id = result['node_id']
    os.makedirs(out_dir, exist_ok=True)
    written = {}
    for suffix, contents in (('.crt', result['certificate']),
                             ('.key', result['private_key']),
                             ('-ca.crt', result['ca_certificate'])):
        path = os.path.join(out_dir, f"{node_id}{suffix}")
        with open(path, 'w') as handle:
            handle.write(contents)
        written[suffix.lstrip('-.').replace('crt', 'certificate')] = path

    output.ok(f"Claimed node {node_id} (mac {result['mac_addr']})")
    output.emit_kv(None, {'node_id': node_id, 'mac_addr': result['mac_addr'], **written})


@node.command('camera-stream')
@click.argument('node_id')
@click.option('--group', 'group_id', help="The node's group; defaults to the group holding it.")
@click.option('--channel', help='KVS signaling channel; defaults to rmng-v1-<node_id>.')
@click.option('--duration', type=click.IntRange(min=1), help='Stop after this many seconds.')
@click.option('--stats-only', is_flag=True, help='Print stream statistics instead of opening a video window.')
@click.option('--save', 'save_path', type=click.Path(dir_okay=False),
              help='Record the video to this file.')
@click.option('--local', 'mode', flag_value='local',
              help="Signal over the node's Local Control service on the LAN instead of KVS.")
@click.option('--auto', 'mode', flag_value='auto',
              help='Try --local first and fall back to KVS signaling.')
@click.option('--host', help='Local Control host or IP; defaults to an mDNS lookup of the node.')
@click.option('--port', type=click.IntRange(1, 65535),
              help='Local Control port; defaults to the mDNS record, else 8080.')
@click.option('--pop', help="Local Control PoP; defaults to the node's reported value.")
@pass_user
def camera_stream(user, node_id, group_id, channel, duration, stats_only, save_path, mode, host, port, pop):
    """View NODE_ID's live video over WebRTC, as a viewer like the phone app.

    Signaling goes through KVS by default. --local signals over the node's Local Control service instead, so it needs the node on the same LAN.
    """
    import asyncio

    if not mode and (host or port or pop):
        raise click.UsageError('--host, --port and --pop need --local or --auto.')
    if mode:
        from ..sdk.local_ctrl import LocalControlError
        try:
            _stream_local(user, node_id, group_id, host, port, pop, duration, stats_only, save_path)
            return
        except LocalControlError as e:
            if mode == 'local':
                output.fail(f"Local streaming failed: {e}")
            output.warn(f"Local streaming failed ({e}); falling back to KVS signaling")
        except KeyboardInterrupt:
            output.info("Stream stopped")
            return

    from ..sdk import kvs_viewer

    user.verify_cors = False  # viewing a stream does not need the deployment's CORS setup checked
    assumed = _kvs_credentials(user, node_id, group_id)
    credentials = kvs_viewer.AWSCredentials(assumed['access_key'], assumed['secret_key'],
                                            assumed['session_token'], user.region, assumed.get('expiration'))
    channel = channel or f"rmng-v1-{node_id}"
    output.info(f"Viewing {channel} ({user.region})")
    try:
        asyncio.run(kvs_viewer.start_kvs_streaming(credentials, channel, save_path=save_path,
                                                   duration=duration, stats_only=stats_only))
    except KeyboardInterrupt:
        output.info("Stream stopped")



def _kvs_credentials(user, node_id, group_id):
    """KVS credentials for node_id. The node's group comes from the cache when it is
    there, since finding it lists every group; a cached group that is refused is
    looked up again once."""
    from ..sdk import kvs_cache
    group_key = f"group/{user.region}/{user.username}/{node_id}"
    group = group_id or kvs_cache.get(group_key)
    from_cache = group is not None and not group_id
    if group is None:
        group = user.node_group(node_id)
    try:
        assumed = user.get_node_service_credentials(node_id, ['kvs'], group_id=group)
    except AssertionError:
        if not from_cache:
            raise
        kvs_cache.drop(group_key)
        group, from_cache = user.node_group(node_id), False
        assumed = user.get_node_service_credentials(node_id, ['kvs'], group_id=group)
    if group and not group_id and not from_cache:
        kvs_cache.put(group_key, group)
    return assumed

def _stream_local(user, node_id, group_id, host, port, pop, duration, stats_only, save_path):
    """Stream NODE_ID over Local Control signaling; raises LocalControlError when no stream was set up."""
    import asyncio

    from ..sdk import local_ctrl, local_viewer

    username = None
    try:
        if pop is None:
            info = local_ctrl.fetch_local_control_info(user, node_id, group_id)
            if info is None:
                raise local_ctrl.LocalControlError(f"node {node_id} reports no Local Control service")
            pop, username = info.pop, info.username
        host, port = local_ctrl.resolve_endpoint(node_id, host, port)
    except local_ctrl.LocalControlError:
        raise
    except Exception as e:
        raise local_ctrl.LocalControlError(f"{type(e).__name__}: {e}") from e
    output.info(f"Viewing {node_id} over Local Control at {host}:{port}")
    asyncio.run(local_viewer.start_local_streaming(host, port, pop=pop, username=username, save_path=save_path,
                                                   duration=duration, stats_only=stats_only))
