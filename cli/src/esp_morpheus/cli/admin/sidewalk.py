# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""`morpheus admin sidewalk-sim` — a simulated Amazon Sidewalk device.

Here rather than beside `device-sim` because the radio half stands in for AWS IoT Wireless, which means
publishing into the account directly with AWS credentials.
"""

import click

from .. import output, sims
from ..context import pass_session


@click.command('sidewalk-sim')
@click.argument('name')
@click.option('--init', 'init', is_flag=True,
              help='Create the device NAME, unprovisioned, and exit. `app-sim ... sidewalk-prov NAME` '
                   'provisions it.')
@click.option('--config', 'config_file', type=click.Path(exists=True, dir_okay=False),
              help='With --init: the node config the device sends. Default: a light with Name, Power '
                   'and Brightness.')
@click.option('--mac', help='With --init: the device MAC. Default: a random locally administered one.')
@pass_session
def sidewalk_sim(session, name, init, config_file, mac):
    """Run the Sidewalk device simulator NAME, or create it with --init."""
    from ...sims.sidewalk_device import SidewalkDeviceSim, state_dir_for

    try:
        state_dir = state_dir_for(name)
        if init:
            config = (output.read_json_file(config_file, 'node config') if config_file
                      else SidewalkDeviceSim.default_config())
            device = SidewalkDeviceSim.create(state_dir, config, mac)
            output.ok(f"Created Sidewalk device {name} with MAC {device.read_mac()}")
            return
        settings = session.require_aws()
        device = SidewalkDeviceSim(state_dir, outputs=settings.raw)
    except (OSError, ValueError) as e:
        output.fail(str(e))
    sims.run(device, sims.sidewalk_shell, f"sidewalk:{name}", 'sidewalk_sim')
