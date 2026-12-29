# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

import asyncio
import datetime
import json
import os
import pathlib
import time
from queue import Empty, Queue

from prompt_toolkit import PromptSession

from .. import paths
from ..outputs import RmngSettings
from ..sdk.group import Group
from ..sdk.sidewalk import provision_sidewalk
from ..sdk.user import User, user_log
from ..sdk.util import shadow_to_unstructured, timezone_param, write_timezone
from . import prov_ble
from .sidewalk_device import SidewalkDeviceSim, state_dir_for

# Never CWD-anchored: a cache that looks empty from a new directory would re-fetch every node
# config the app already had.
APP_CACHE_DIR = str(paths.sim_cache_dir('app'))
CLAIM_DISABLED_MSG = 'Assisted claiming is not enabled on this deployment. Deploy the stack with claiming enabled'
# The operators the firmware trigger codec accepts.
TRIGGER_OPERATORS = ("eq", "ne", "gt", "lt", "ge", "le")

# ANSI color codes
blue = "\033[94m"
reset = "\033[0m"

class AppSim:
    def __init__(self, user_id, config_path=None, rmng_outputs_path=None, user=None):
        """Initialize the app simulator.

        `user` is an already-resolved User. Pass it to drive any account in the deployment,
        including one test_config.json does not carry; the file is read only to look an identity
        up, so an injected user needs no config at all.
        """
        self.user_id = user_id

        self.settings = RmngSettings.from_source(rmng_outputs_path)
        config_path = config_path or paths.test_config_path(self.settings.account_id, self.settings.region)

        self.config = {}
        self.user = user
        if self.user is None:
            with open(config_path) as f:
                self.config = json.load(f)
            self.user = self._get_user_config(user_id)
            if not self.user:
                raise ValueError(f"Failed to find user configuration for user {user_id}")

        # Initialize state
        self.message_queue = Queue()
        self.group_api = Group(self.user)
        self.selected_group = None

        # Cache for device states
        self.device_states = {}  # Format: {device_id: {"reported": state_dict, "timestamp": timestamp}}

        # Nodes whose pushed shadow updates print; None prints every node, the rest go to -v.
        self.shadow_focus = None

        # Register shadow callback
        self.user_on_named_shadow_updated = self.user.on_named_shadow_updated
        self.user.on_named_shadow_updated = self.on_named_shadow_updated

        # Initialize counters for statistics
        self.shadow_ops_count = 0
        self.http_api_count = 0
        self.mqtt_msg_count = 0

        # Ensure cache directory exists
        os.makedirs(APP_CACHE_DIR, exist_ok=True)

    def _get_user_config(self, user_id):
        users = self.config.get('users', [])
        try:
            index = int(user_id)
            if 0 <= index < len(users):
                user_config = users[index]
            else:
                raise ValueError
        except ValueError:
            for user in users:
                if user.get('name') == user_id:
                    user_config = user
                    break
            else:
                print(f"Error: User '{user_id}' not found")
                return None

        username = user_config.get('name')
        password = user_config.get('password')
        is_admin = user_config.get('admin', False)

        if not username or not password:
            print(f"Error: Missing required configuration for user {user_id}")
            return None

        return User.from_settings(self.settings, username, password, is_admin=is_admin)

    def _format_timestamp(self, timestamp):
        """Helper to format timestamp for JSON serialization"""
        if hasattr(timestamp, 'isoformat'):  # If it's a datetime object
            return timestamp.isoformat()
        return timestamp

    def _stats_line(self):
        return f"Stats: Shadow operations: {self.shadow_ops_count}, MQTT messages: {self.mqtt_msg_count} HTTP API calls: {self.http_api_count}"

    def _print_stats(self):
        """Print statistics in colored output"""
        # ANSI color codes
        CYAN = '\033[96m'
        RESET = '\033[0m'

        print(f"{CYAN}{self._stats_line()}{RESET}")

    def _trace_stats(self):
        """Print the running statistics under -v only."""
        user_log(self._stats_line())

    def _announces(self, topic, thing_name):
        """Whether a shadow message prints: "$aws/things/n1/shadow/name/s/update/accepted" -> True when n1 is in focus. A get/accepted reply -> False."""
        if not topic.endswith('/update/accepted'):
            return False
        return self.shadow_focus is None or thing_name in self.shadow_focus

    def on_named_shadow_updated(self, shadow_name, payload):
        """Callback for named shadow updates"""
        try:
            # Receiving shadow updates is not a billable shadow operation
            # but it is a billable MQTT message
            self.mqtt_msg_count += 1
            self._trace_stats()

            # Extract the device name from the topic
            # Topic format: $aws/things/{thing_name}/shadow/name/{shadow_name}/update/accepted
            # or: $aws/things/{thing_name}/shadow/name/{shadow_name}/get/accepted
            topic = payload.get('topic')
            if not topic:
                print("Error: No topic found in payload")
                return

            topic_parts = topic.split('/')
            if len(topic_parts) < 4:
                print("Error: Invalid topic format")
                return

            thing_name = topic_parts[2]  # Device name is the third part (index 2)

            # Extract shadow state from the payload
            shadow_state = shadow_to_unstructured(payload["state"])

            # Get timestamp for our records
            timestamp = self._format_timestamp(payload.get('timestamp'))

            # Update device state cache if there's reported state
            if "state" in shadow_state and "reported" in shadow_state["state"]:
                self.device_states[thing_name] = {
                    "reported": shadow_state["state"]["reported"],
                    "timestamp": timestamp
                }

            announce = self._announces(topic, thing_name)
            version = shadow_state.get("version", "?")
            for kind in ("reported", "desired"):
                if kind in shadow_state.get("state", {}):
                    prefix = f"[{thing_name}][{shadow_name}][v{version}][{kind}]"
                    if announce:
                        print(f"{prefix} {blue}updated to{reset} {shadow_state['state'][kind]}")
                    else:
                        user_log(f"{prefix} updated to {shadow_state['state'][kind]}")

            # call the replaced callback
            self.user_on_named_shadow_updated(shadow_name, payload, announce=False)

        except Exception as e:
            print(f"Error parsing named shadow update: {str(e)}")
            print("Debug - Payload:", json.dumps(payload, indent=2))
            import traceback
            print(traceback.format_exc())

    def _fetch_node_configs(self, group_id, selected_group, devices_in_subgroups):
        """Fetch node configurations for all devices in a group, using cached values when possible"""
        user_log("Fetching node configurations...")

        # Create the cached configurations directory if it doesn't exist
        os.makedirs(APP_CACHE_DIR, exist_ok=True)
        cache_file = os.path.join(APP_CACHE_DIR, f"{self.user.username}-app-config-cache.json")

        # Load the cached configurations if they exist
        config_cache = {}
        try:
            if os.path.exists(cache_file):
                with open(cache_file) as f:
                    config_cache = json.load(f)
                    user_log(f"Loaded cached configurations for {len(config_cache)} devices")
        except Exception as e:
            print(f"Error loading cached configurations: {str(e)}")

        # Set to track which device configs we've already fetched
        fetched_configs = set()

        # Flag to track if cache was modified
        cache_modified = False

        # First, try to fetch node configurations for devices in the main group (not in subgroups)
        try:
            for node_id in selected_group.get("node_ids", []):
                if node_id in devices_in_subgroups:
                    continue  # Skip devices in subgroups for now

                # Check if we have this device's shadow state with ncfg_ver
                current_ncfg_ver = None
                if node_id in self.device_states and 'reported' in self.device_states[node_id] and \
                   'ncfg_ver' in self.device_states[node_id]['reported']:
                    current_ncfg_ver = self.device_states[node_id]['reported']['ncfg_ver']
                    user_log(f"Device {node_id} has ncfg_ver: {current_ncfg_ver}")

                # Check if we have a cached configuration that matches the current ncfg_ver
                cached = False
                if node_id in config_cache and 'ncfg_ver' in config_cache[node_id] and 'config' in config_cache[node_id]:
                    if current_ncfg_ver is not None and config_cache[node_id]['ncfg_ver'] == current_ncfg_ver:
                        user_log(f"Using cached configuration for device {node_id} with ncfg_ver {current_ncfg_ver}")
                        fetched_configs.add(node_id)
                        cached = True

                # If not cached or ncfg_ver doesn't match, fetch the configuration
                if not cached:
                    user_log(f"Fetching configuration for device {node_id}")
                    try:
                        node_config = self.user.get_node_config(group_id, "", node_id)
                        self.http_api_count += 1
                        self._trace_stats()

                        # Cache the configuration with its ncfg_ver
                        if node_config:
                            user_log(f"Received configuration for device {node_id}")
                            if node_id not in config_cache:
                                config_cache[node_id] = {}

                            # Check if we need to update the cache
                            cache_needs_update = (
                                node_id not in config_cache or
                                'config' not in config_cache[node_id] or
                                config_cache[node_id]['config'] != node_config or
                                (current_ncfg_ver is not None and
                                 ('ncfg_ver' not in config_cache[node_id] or
                                  config_cache[node_id]['ncfg_ver'] != current_ncfg_ver))
                            )

                            if cache_needs_update:
                                config_cache[node_id]['config'] = node_config
                                if current_ncfg_ver is not None:
                                    config_cache[node_id]['ncfg_ver'] = current_ncfg_ver
                                cache_modified = True
                                user_log(f"Updated cache for device {node_id}")

                            fetched_configs.add(node_id)
                    except Exception as e:
                        print(f"Error fetching configuration for device {node_id}: {str(e)}")
        except Exception as e:
            print(f"Error fetching configurations for main group devices: {str(e)}")

        # Now, fetch configurations for devices in subgroups
        for subgroup in selected_group.get("subgroups", []):
            subgroup_id = subgroup["subgroup_id"]
            try:
                for node_id in subgroup.get("node_ids", []):
                    if node_id in fetched_configs:
                        continue  # Skip if we already fetched this device's config

                    # Check if we have this device's shadow state with ncfg_ver
                    current_ncfg_ver = None
                    if node_id in self.device_states and 'reported' in self.device_states[node_id] and \
                       'ncfg_ver' in self.device_states[node_id]['reported']:
                        current_ncfg_ver = self.device_states[node_id]['reported']['ncfg_ver']
                        user_log(f"Device {node_id} in subgroup {subgroup_id} has ncfg_ver: {current_ncfg_ver}")

                    # Check if we have a cached configuration that matches the current ncfg_ver
                    cached = False
                    if node_id in config_cache and 'ncfg_ver' in config_cache[node_id] and 'config' in config_cache[node_id]:
                        if current_ncfg_ver is not None and config_cache[node_id]['ncfg_ver'] == current_ncfg_ver:
                            user_log(f"Using cached configuration for device {node_id} in subgroup {subgroup_id} with ncfg_ver {current_ncfg_ver}")
                            fetched_configs.add(node_id)
                            cached = True

                    # If not cached or ncfg_ver doesn't match, fetch the configuration
                    if not cached:
                        user_log(f"Fetching configuration for device {node_id} in subgroup {subgroup_id}")
                        try:
                            node_config = self.user.get_node_config(group_id, subgroup_id, node_id)
                            self.http_api_count += 1
                            self._trace_stats()

                            # Cache the configuration with its ncfg_ver
                            if node_config:
                                user_log(f"Received configuration for device {node_id} in subgroup {subgroup_id}")
                                if node_id not in config_cache:
                                    config_cache[node_id] = {}

                                # Check if we need to update the cache
                                cache_needs_update = (
                                    node_id not in config_cache or
                                    'config' not in config_cache[node_id] or
                                    config_cache[node_id]['config'] != node_config or
                                    (current_ncfg_ver is not None and
                                     ('ncfg_ver' not in config_cache[node_id] or
                                      config_cache[node_id]['ncfg_ver'] != current_ncfg_ver))
                                )

                                if cache_needs_update:
                                    config_cache[node_id]['config'] = node_config
                                    if current_ncfg_ver is not None:
                                        config_cache[node_id]['ncfg_ver'] = current_ncfg_ver
                                    cache_modified = True
                                    user_log(f"Updated cache for device {node_id} in subgroup {subgroup_id}")

                                fetched_configs.add(node_id)
                        except Exception as e:
                            print(f"Error fetching configuration for device {node_id} in subgroup {subgroup_id}: {str(e)}")
            except Exception as e:
                print(f"Error fetching configurations for subgroup {subgroup_id}: {str(e)}")

        # Save the updated cache only if it was modified
        if cache_modified:
            try:
                with open(cache_file, 'w') as f:
                    json.dump(config_cache, f, indent=2)
                user_log(f"Saved {len(config_cache)} cached configurations to {cache_file}")
            except Exception as e:
                print(f"Warning: Could not save config cache: {str(e)}")
        else:
            user_log("No changes to configuration cache, skipping file write")

    def _read_device_shadows(self, group_id, selected_group, devices_in_subgroups, timeout=5):
        """Read all device shadows to get their current state including ncfg_ver values"""
        user_log("Reading device shadows to determine configuration status...")

        # Create a mapping of device to its shadow names
        device_shadows = {}
        base_shadow = f"params-{group_id}"

        # First, identify devices that are in subgroups and map each device to its shadow name
        for node_id in selected_group.get("node_ids", []):
            if node_id not in devices_in_subgroups:
                device_shadows[node_id] = base_shadow

        for node_id in devices_in_subgroups:
            device_shadows[node_id] = self._node_shadow_name(selected_group, node_id)

        # Read shadows synchronously for each device
        read_count = 0
        success_count = 0

        for node_id, shadow_name in device_shadows.items():
            try:
                user_log(f"Reading shadow for device {node_id}: {shadow_name}")
                read_count += 1
                if not self.user.read_shadow(node_id, shadow_name):
                    print(f"Failed to read shadow for device {node_id}: {shadow_name}")
                    continue

                shadow_data = self.user.shadow_queue.get(timeout=timeout)

                # This is a billable shadow operation
                self.shadow_ops_count += 1
                self.mqtt_msg_count += 1
                self._trace_stats()

                if shadow_data:
                    # Extract the reported state from the response
                    if 'state' in shadow_data and 'reported' in shadow_data['state']:
                        reported_state = shadow_data['state']['reported']
                        timestamp = self._format_timestamp(shadow_data.get('timestamp'))

                        # Store in device_states cache
                        self.device_states[node_id] = {
                            "reported": reported_state,
                            "timestamp": timestamp
                        }
                        user_log(f"Shadow state for {node_id}: {json.dumps(reported_state)}")
                        success_count += 1
                    else:
                        print(f"No reported state found in shadow for device {node_id}")
                else:
                    print(f"Failed to read shadow for device {node_id}")
            except Exception as e:
                print(f"Error reading shadow for device {node_id}: {str(e)}")

        print(f"Successfully read shadow data for {success_count} of {read_count} devices")
        return True

    def list_groups(self):
        """List all groups associated with the user"""
        if not self.user:
            print("Error: User not initialized")
            return False

        try:
            response = self.user.make_api_request('GET', '/v1/groups')
            self.http_api_count += 1
            self._trace_stats()
            if not response:
                print("Error: Failed to get groups")
                return False

            groups_data = response.json()
            print("\nGroups:")
            print(json.dumps(groups_data, indent=2))

            # Store groups for later use
            self.groups = groups_data.get('groups', [])

            # Update our API statistics
            self._trace_stats()
            return True

        except Exception as e:
            print(f"Error listing groups: {str(e)}")
            return False

    @staticmethod
    def _node_shadow_name(group, node_id):
        """Name the params shadow a node publishes to: "params-<group>", plus its sorted subgroup IDs, e.g. "params-ge5aq6-dpw"."""
        subgroups = sorted(sg["subgroup_id"] for sg in group.get("subgroups", []) if node_id in sg.get("node_ids", []))
        return "-".join([f"params-{group['group_id']}", *subgroups])

    def _find_group(self, group_id=None):
        """Fetch the user's groups and return the one named group_id, or the only group when group_id is None; None when neither exists."""
        groups_data = None
        try:
            response = self.user.make_api_request('GET', '/v1/groups')
            self.http_api_count += 1
            self._trace_stats()
            if not response:
                print("Error: Failed to get groups")
                return None
            groups_data = response.json()
        except Exception as e:
            print(f"Error getting groups: {str(e)}")
            return None

        if not groups_data.get("groups"):
            print("No groups available to select")
            return None

        # If no group_id provided and only one group exists, auto-select it
        if not group_id and len(groups_data["groups"]) == 1:
            group_id = groups_data["groups"][0]["group_id"]
            print(f"Auto-selecting the only available group: {group_id}")
        elif not group_id:
            print("Please specify a group ID. Available groups:")
            for group in groups_data["groups"]:
                print(f"  {group['group_id']}: {group.get('group_name', 'Unnamed Group')}")
            return None

        selected_group = next((g for g in groups_data["groups"] if g["group_id"] == group_id), None)
        if not selected_group:
            print(f"Group {group_id} not found")
        return selected_group

    def use_group(self, group_id=None):
        """Select a group without the per-node shadow reads and config fetches of select_home, for a command that works on one node."""
        group = self._find_group(group_id)
        if not group:
            return False
        self.selected_group = group
        print(f"Selected group: {group['group_id']}")
        return True

    def select_home(self, group_id=None):
        """Select a home (group) and subscribe to all its devices' shadows"""
        selected_group = self._find_group(group_id)
        if not selected_group:
            return False
        group_id = selected_group["group_id"]

        # First, identify devices that are in subgroups
        devices_in_subgroups = set()
        for subgroup in selected_group.get("subgroups", []):
            for node_id in subgroup.get("node_ids", []):
                devices_in_subgroups.add(node_id)

        # Subscribe to shadows for all devices
        device_shadows = {}
        all_shadows = set()
        base_shadow = f"params-{group_id}"

        # Add base shadow only for devices not in any subgroup
        for node_id in selected_group.get("node_ids", []):
            if node_id not in devices_in_subgroups:
                device_shadows[node_id] = [base_shadow]
                all_shadows.add(base_shadow)

        for node_id in devices_in_subgroups:
            shadow_with_subgroups = self._node_shadow_name(selected_group, node_id)
            device_shadows[node_id] = [shadow_with_subgroups]
            all_shadows.add(shadow_with_subgroups)

        # Subscribe to shadow topics for updates
        user_log(f"Subscribing to shadows for group {group_id}:")
        for shadow_name in sorted(all_shadows):
            user_log(f"  {shadow_name}")
            if not self.user.subscribe_to_named_shadows('+', [shadow_name]):
                print(f"Failed to subscribe to shadow {shadow_name}")
                return False
            # This is a shadow subscription (billable shadow operation)
            self.shadow_ops_count += 1
            # MQTT subscription itself is also a message
            self.mqtt_msg_count += 3
            self._trace_stats()

        # Read all device shadows to get their current state including ncfg_ver
        self._read_device_shadows(group_id, selected_group, devices_in_subgroups)

        self.selected_group = selected_group
        print(f"\nSelected group: {group_id}")

        # Print device to shadow mapping for debugging
        user_log("Device shadow mappings:")
        for device, shadows in device_shadows.items():
            user_log(f"  {device}: {', '.join(shadows)}")

        # Then fetch node configurations for all devices
        self._fetch_node_configs(group_id, selected_group, devices_in_subgroups)

        return True

    def start(self, auto_select=True):
        """Start the app simulation; auto_select=False leaves even a user's only group unselected."""
        print(f"Starting app simulator for user: {self.user.username}")

        # Authenticate user
        if not self.user.get_aws_credentials():
            print("Failed to authenticate user")
            return False
        print("User authenticated successfully")
        self.http_api_count += 1
        self._trace_stats()

        # Connect to MQTT
        credentials = self.user.assume_role()
        if not credentials:
            print("Failed to assume role")
            return False
        print("Role assumed successfully")
        self.http_api_count += 1
        self._trace_stats()

        if not self.user.mqtt_connect():  # No need to pass credentials, mqtt_connect will get them if needed
            print("Failed to connect to MQTT")
            return False
        print("Connected to MQTT successfully")
        # MQTT connection establishment counts as a message
        self.mqtt_msg_count += 1
        self.http_api_count += 1
        self._trace_stats()

        # List groups
        groups_data = self.group_api.list_groups()
        self.http_api_count += 1
        self._trace_stats()

        if "groups" in groups_data:
            user_log(f"User's Groups: {json.dumps(groups_data)}")
            for group in groups_data["groups"]:
                self.user.add_group_id(group["group_id"])
            print(f"Retrieved and stored {len(self.user.get_group_ids())} groups for user {self.user.username}")

            # Auto-select home if only one group exists
            if auto_select and len(groups_data["groups"]) == 1:
                group_id = groups_data["groups"][0]["group_id"]
                selected_group = groups_data["groups"][0]

                # First, identify devices that are in subgroups
                devices_in_subgroups = set()
                for subgroup in selected_group.get("subgroups", []):
                    for node_id in subgroup.get("node_ids", []):
                        devices_in_subgroups.add(node_id)

                print(f"Auto-selecting the only available group: {group_id}")

                # Setup shadow subscriptions and read current shadow states
                if self.select_home(group_id):
                    print("Home selection completed successfully")
                else:
                    print("Warning: Could not auto-select home")
        else:
            print("No groups found for the user")

        return True

    def stop(self):
        """Stop the app simulation"""
        if self.user:
            self.user.mqtt_disconnect()
        print("Disconnected from MQTT")

    def _node_transport(self, node_id):
        """The node's cloud transport from GET /v1/groups, which picks the topic its to-node messages go on."""
        details = (self.selected_group or {}).get('node_details', {}).get(node_id) or {}
        return details.get('cloud_transport')

    def handle_device_command(self, sub_command, args):
        """Handle device-related commands"""
        if sub_command == "update":
            if len(args) < 2:
                print("Usage: update <device_name> <json_payload>")
                return
            device_name = args[0]
            try:
                payload = json.loads(" ".join(args[1:]))
            except json.JSONDecodeError:
                print("Error: Invalid JSON payload")
                return

            if not self.selected_group:
                print("Error: No group selected. Use 'select' command first.")
                return

            in_subgroup = any(device_name in sg.get("node_ids", []) for sg in self.selected_group.get("subgroups", []))
            if not in_subgroup and device_name not in self.selected_group.get("node_ids", []):
                print(f"Error: Device '{device_name}' not found in the selected group or its subgroups")
                return

            topic_name = f"{self._node_shadow_name(self.selected_group, device_name)}/params"

            success = self.user.mqtt_publish_to_topic(
                device_name, topic_name, payload, transport=self._node_transport(device_name))
            if success:
                print(f"Published update to device {device_name} on topic {topic_name}:")
                print(json.dumps(payload, indent=2))
                # Increment shadow operations counter (billable update)
                self.shadow_ops_count += 1
                # Increment MQTT message counter (publishing is a billable MQTT message)
                self.mqtt_msg_count += 1
                self._trace_stats()
            else:
                print(f"Failed to publish update to device {device_name}")
            return
        else:
            print(f"Error: Unknown device command '{sub_command}'")
            return False

    def handle_update_group_command(self, args):
        """Publish a device-type-addressed payload to the selected group's control topic"""
        if not self.selected_group:
            print("Error: No group selected. Use 'select' command first.")
            return
        if len(args) < 1:
            print('Usage: update_group <json_payload>')
            print('  e.g. update_group {"esp.device.light": {"params": {"esp.param.power": true}}}')
            return

        try:
            payload = json.loads(" ".join(args))
        except json.JSONDecodeError:
            print("Error: Invalid JSON payload")
            return

        group_id = self.selected_group['group_id']
        if self.user.mqtt_publish_to_group_control(group_id, payload):
            print(f"Published update to group {group_id}:")
            print(json.dumps(payload, indent=2))
            self.shadow_ops_count += 1
            self.mqtt_msg_count += 1
            self._trace_stats()
        else:
            print(f"Failed to publish update to group {group_id}")

    def handle_update_subgroup_command(self, args):
        """Publish a device-type-addressed payload to a subgroup's control topic"""
        if not self.selected_group:
            print("Error: No group selected. Use 'select' command first.")
            return
        if len(args) < 2:
            print('Usage: update_subgroup <subgroup_id> <json_payload>')
            print('  e.g. update_subgroup sg1 {"esp.device.light": {"params": {"esp.param.power": true}}}')
            subgroups = self.selected_group.get("subgroups", [])
            if subgroups:
                print(f"Available subgroups: {', '.join(s['subgroup_id'] for s in subgroups)}")
            return

        subgroup_id = args[0]
        try:
            payload = json.loads(" ".join(args[1:]))
        except json.JSONDecodeError:
            print("Error: Invalid JSON payload")
            return

        # Verify the subgroup belongs to the selected group
        if not any(s["subgroup_id"] == subgroup_id for s in self.selected_group.get("subgroups", [])):
            print(f"Error: Subgroup {subgroup_id} not found in the selected group")
            return

        group_id = self.selected_group['group_id']
        if self.user.mqtt_publish_to_group_control(group_id, payload, subgroup_id=subgroup_id):
            print(f"Published update to subgroup {subgroup_id} in group {group_id}:")
            print(json.dumps(payload, indent=2))
            self.shadow_ops_count += 1
            self.mqtt_msg_count += 1
            self._trace_stats()
        else:
            print(f"Failed to publish update to subgroup {subgroup_id}")

    def _get_next_trigger_id(self, automation_id, device_id, existing_triggers):
        """Generate the next trigger ID for a device

        Args:
            automation_id (str): The ID of the automation
            device_id (str): The ID of the device
            existing_triggers (list): List of existing triggers for the device

        Returns:
            str: The next trigger ID in the format <device_id>~<automation_id>~<3digitID>
        """
        # Find the maximum trigger ID for this automation and device
        max_sequence = -1

        if existing_triggers:
            for trigger in existing_triggers:
                trigger_id = trigger.get("id", "")
                # Check if this trigger belongs to our automation and device
                expected_prefix = f"{device_id}~{automation_id}~"
                if trigger_id.startswith(expected_prefix):
                    # Extract the 3-digit sequence
                    try:
                        sequence = int(trigger_id.split("~")[-1])
                        max_sequence = max(max_sequence, sequence)
                    except (ValueError, IndexError):
                        # Skip invalid trigger IDs
                        continue

        # Next sequence is one more than the maximum found, or 0 if none found
        next_sequence = max_sequence + 1 if max_sequence >= 0 else 0

        # Format with leading zeros to ensure 3 digits
        return f"{device_id}~{automation_id}~{next_sequence:03d}"

    def create_empty_automation(self, group_id, name):
        """Create an empty automation to get an automation ID"""
        if not group_id:
            print("Error: Group ID is required")
            return None

        empty_automation = {
            "name": name,
            "conditions": {"and": []},
            "actions": {"targets": []}
        }

        response = self.user.create_automation(group_id, empty_automation)
        self.http_api_count += 1
        self._trace_stats()

        if not response:
            print("Failed to create empty automation")
            return None

        print(f"Created empty automation: {json.dumps(response, indent=2)}")
        # Create returns the new id under 'automation_id'; 'id' kept as a fallback.
        return response.get('automation_id') or response.get('id')

    @staticmethod
    def _parse_cli_value(value_str):
        """Coerce a CLI token to a JSON scalar: "50" -> 50, "true" -> True, "warm" -> "warm"."""
        if value_str.lower() == 'true':
            return True
        if value_str.lower() == 'false':
            return False
        try:
            return float(value_str) if '.' in value_str else int(value_str)
        except ValueError:
            return value_str

    def add_trigger(self, group_id, node_id, automation_id, path, operator, value):
        """Add a trigger to a node for an automation

        Args:
            group_id (str): Group ID
            node_id (str): Node ID (the physical device)
            automation_id (str): Automation ID
            path (str): Device.Param path within the node (e.g., Light.Brightness)
            operator (str): One of TRIGGER_OPERATORS
            value: Value to compare with
        """
        if not group_id or not node_id or not automation_id:
            print("Error: Group ID, node ID, and automation ID are required")
            return None

        # Get existing triggers
        existing_triggers = self.user.get_node_trigger(group_id, node_id)
        self.http_api_count += 1
        self._trace_stats()

        triggers = []
        if existing_triggers and 'triggers' in existing_triggers:
            triggers = existing_triggers['triggers']

        # Generate trigger ID based on existing triggers
        trigger_id = self._get_next_trigger_id(automation_id, node_id, triggers)

        # Add new trigger
        new_trigger = {
            "id": trigger_id,
            "path": path,
            "operator": operator,
            "value": value
        }

        triggers.append(new_trigger)

        # Update triggers
        success = self.user.set_node_trigger(
            group_id,
            node_id,
            json.dumps({"triggers": triggers})
        )
        self.http_api_count += 1
        self._trace_stats()

        if not success:
            print(f"Failed to add trigger to node {node_id}, path {path}")
            return None

        print(f"Added trigger {trigger_id} to node {node_id}, path {path}")
        return trigger_id

    def update_automation(self, group_id, automation_id, automation):
        """Write back a fetched automation; PUT replaces it whole, so every field it carries is kept."""
        if not group_id or not automation_id:
            print("Error: Group ID and automation ID are required")
            return False

        body = {k: v for k, v in automation.items() if k != "id"}
        response = self.user.update_automation(group_id, automation_id, body)
        self.http_api_count += 1
        self._trace_stats()

        if not response:
            print(f"Failed to update automation {automation_id}")
            return False

        print(f"Updated automation {automation_id}")
        print(json.dumps(response, indent=2))
        return True

    def handle_automation_command(self, args):
        """Handle automation-related commands and their subcommands"""
        if not self.selected_group:
            print("Error: No group selected. Use 'select' command first.")
            return

        group_id = self.selected_group['group_id']

        if len(args) == 0:
            print("Usage: automation create <name>")
            print("       automation add-trigger <automation_id> <node_id> <device> <param> <operator> <value>")
            print("       automation add-action <automation_id> <node> <path> <value>")
            print("       automation complete <automation_id>")
            print("       automation list")
            print("       automation get <automation_id>")
            print("       automation delete <automation_id>")
            return

        sub_command = args[0].lower()

        if sub_command == "create":
            if len(args) < 2:
                print("Usage: automation create <name>")
                return

            name = " ".join(args[1:])
            print(f"Creating automation: {name}")

            # Step 1: Create empty automation
            automation_id = self.create_empty_automation(group_id, name)
            if not automation_id:
                return

            print("\nAutomation created with ID: " + automation_id)
            print(f"Available nodes in your group: {', '.join(self.selected_group.get('node_ids', []))}")
            print("Next, add triggers with: automation add-trigger " + automation_id + " <node_id> <device> <param> <operator> <value>")
            print("Example: automation add-trigger " + automation_id + " node_multi Light Brightness gt 50")

        elif sub_command == "add-trigger":
            if len(args) < 7:
                print("Usage: automation add-trigger <automation_id> <node_id> <device> <param> <operator> <value>")
                print("  <device> <param>: IDs within the node, e.g. Light Brightness")
                print(f"  <operator>: one of {', '.join(TRIGGER_OPERATORS)}")
                print(f"Available nodes in your group: {', '.join(self.selected_group.get('node_ids', []))}")
                return

            automation_id = args[1]
            node_id = args[2]
            path = f"{args[3]}.{args[4]}"
            operator = args[5].lower()
            value = self._parse_cli_value(" ".join(args[6:]))

            if operator not in TRIGGER_OPERATORS:
                print(f"Error: Operator {operator} is not supported. Use one of: {', '.join(TRIGGER_OPERATORS)}")
                return

            # Verify the node exists in the group
            if node_id not in self.selected_group.get('node_ids', []):
                print(f"Error: Node {node_id} not found in the current group")
                print(f"Available nodes: {', '.join(self.selected_group.get('node_ids', []))}")
                return

            # First get the existing automation to extract its current state
            automation = self.user.get_automation(group_id, automation_id)
            self.http_api_count += 1
            self._trace_stats()

            if not automation:
                print(f"Automation {automation_id} not found")
                return

            trigger_id = self.add_trigger(group_id, node_id, automation_id, path, operator, value)
            if not trigger_id:
                return

            trigger_ids = automation.setdefault("conditions", {}).setdefault("and", [])
            if trigger_id not in trigger_ids:
                trigger_ids.append(trigger_id)

            self.update_automation(group_id, automation_id, automation)
            print(f"Trigger added with ID: {trigger_id} and linked to automation {automation_id}")
            print("Add more triggers or add actions with: automation add-action " + automation_id + " <node> <path> <value>")
            print("Example: automation add-action " + automation_id + " node_multi Light.Power true")

        elif sub_command == "add-action":
            if len(args) < 5:
                print("Usage: automation add-action <automation_id> <node> <path> <value>")
                print("  <path>: within-node data point, e.g. \"Light.Power\" (default) or \"0x1.0x6.0x0\" (matter)")
                print(f"Available nodes in your group: {', '.join(self.selected_group.get('node_ids', []))}")
                return

            automation_id = args[1]
            node = args[2]
            # Strip quotes a user typed to protect a dotted path (e.g. "Switch1.Power"); otherwise they get stored literally and the action never matches a device.
            path = args[3].strip('"').strip("'")
            value = self._parse_cli_value(" ".join(args[4:]))

            # Verify the node exists in the group
            if node not in self.selected_group.get('node_ids', []):
                print(f"Error: Node {node} not found in the current group")
                print(f"Available nodes: {', '.join(self.selected_group.get('node_ids', []))}")
                return

            # First get the existing automation to add the action
            automation = self.user.get_automation(group_id, automation_id)
            self.http_api_count += 1
            self._trace_stats()

            if not automation:
                print(f"Automation {automation_id} not found")
                return

            action = {
                "node": node,
                "path": path,
                "value": value
            }
            automation.setdefault("actions", {}).setdefault("targets", []).append(action)

            self.update_automation(group_id, automation_id, automation)
            print(f"Action added to automation {automation_id}")
            print(f"Add more actions or complete with: automation complete {automation_id}")

        elif sub_command == "complete":
            if len(args) < 2:
                print("Usage: automation complete <automation_id>")
                return

            automation_id = args[1]

            # Get the current automation
            automation = self.user.get_automation(group_id, automation_id)
            self.http_api_count += 1
            self._trace_stats()

            if not automation:
                print(f"Automation {automation_id} not found")
                return

            # There is no separate "activate" step — an automation is live once created; this just echoes its current state so the user can confirm what was built.
            print(f"Automation {automation_id} (status: {automation.get('status', 'unknown')}):")
            print(json.dumps(automation, indent=2))

        elif sub_command == "list":
            automations = self.user.get_automations(group_id)
            self.http_api_count += 1
            self._trace_stats()

            if automations:
                print("\nAutomations:")
                print(json.dumps(automations, indent=2))
            else:
                print("No automations found or error occurred")

        elif sub_command == "get":
            if len(args) < 2:
                print("Usage: automation get <automation_id>")
                return

            automation_id = args[1]
            automation = self.user.get_automation(group_id, automation_id)
            self.http_api_count += 1
            self._trace_stats()

            if automation:
                print(f"\nAutomation {automation_id}:")
                print(json.dumps(automation, indent=2))
            else:
                print(f"Automation {automation_id} not found or error occurred")

        elif sub_command == "delete":
            if len(args) < 2:
                print("Usage: automation delete <automation_id>")
                return

            automation_id = args[1]

            # First get the automation details to find its triggers
            automation = self.user.get_automation(group_id, automation_id)
            self.http_api_count += 1
            self._trace_stats()

            if not automation:
                print(f"Automation {automation_id} not found")
                return

            conditions = automation.get("conditions", {})
            trigger_ids = conditions.get("and", []) + conditions.get("or", [])

            if trigger_ids:
                print(f"Found {len(trigger_ids)} triggers to clean up")

                # Create a map of node_id -> trigger_ids to minimize API calls
                # With the new trigger ID format: <nodeID>~<automationID>~<3-digit-sequence-number>
                # we can directly extract the node ID from each trigger ID
                node_triggers = {}

                for trigger_id in trigger_ids:
                    # Extract node ID from trigger ID format: <nodeID>~<automationID>~<3-digit-sequence-number>
                    try:
                        # Split the trigger ID and extract the node ID (first part)
                        parts = trigger_id.split('~')
                        if len(parts) == 3:
                            node_id = parts[0]  # First part is the node ID

                            if node_id not in node_triggers:
                                node_triggers[node_id] = []
                            node_triggers[node_id].append(trigger_id)
                        else:
                            print(f"Warning: Invalid trigger ID format: {trigger_id}")
                    except Exception as e:
                        print(f"Error parsing trigger ID {trigger_id}: {str(e)}")

                # Now clean up triggers for each node
                for node_id, triggers_to_remove in node_triggers.items():
                    # Get all triggers for this node
                    existing_triggers = self.user.get_node_trigger(group_id, node_id)
                    self.http_api_count += 1
                    self._trace_stats()

                    if not existing_triggers or 'triggers' not in existing_triggers:
                        continue

                    # Filter out triggers associated with this automation
                    updated_triggers = []
                    for trigger in existing_triggers.get('triggers', []):
                        if trigger.get('id') not in triggers_to_remove:
                            updated_triggers.append(trigger)

                    # Update the node with filtered triggers
                    success = self.user.set_node_trigger(
                        group_id,
                        node_id,
                        json.dumps({"triggers": updated_triggers})
                    )
                    self.http_api_count += 1
                    self._trace_stats()

                    if success:
                        print(f"Removed triggers from node {node_id}")
                    else:
                        print(f"Failed to remove triggers from node {node_id}")

            # Finally delete the automation
            success = self.user.delete_automation(group_id, automation_id)
            self.http_api_count += 1
            self._trace_stats()

            if success:
                print(f"Deleted automation {automation_id}")
            else:
                print(f"Failed to delete automation {automation_id}")

        else:
            print(f"Unknown automation command: {sub_command}")
            print("Available commands: create, add-trigger, add-action, complete, list, get, delete")

    def handle_schedule_command(self, args):
        """Handle schedule-related commands and their subcommands"""
        if not self.selected_group:
            print("Error: No group selected. Use 'select' command first.")
            return

        group_id = self.selected_group['group_id']

        if len(args) == 0:
            print("Usage: schedule set <device> <payload>")
            print("       schedule get <device>")
            print("       schedule delete <device>")
            return

        sub_command = args[0].lower()

        if sub_command == "set":
            if len(args) < 3:
                print("Usage: schedule set <device> <payload>")
                return

            device = args[1]
            try:
                payload = json.loads(" ".join(args[2:]))
            except json.JSONDecodeError:
                print("Error: Invalid JSON payload")
                return

            if not isinstance(payload, list):
                print("Error: Invalid JSON payload; expecting a list of schedule objects")
                return

            # API contract uses snake_case "schedules" — cloud translates
            # to firmware "Schedules" before forwarding over MQTT.
            dict_payload = {"schedules": payload}

            success = self.user.set_node_schedule(group_id, None, device, dict_payload)
            self.http_api_count += 1
            self._trace_stats()

            if success:
                print(f"Set schedule details for device {device}")
            else:
                print(f"Failed to set schedule details for device {device}")

        elif sub_command == "get":
            if len(args) < 2:
                print("Usage: schedule get <device>")
                return

            device = args[1]
            schedule = self.user.get_node_schedule(group_id, None, device)
            self.http_api_count += 1
            self._trace_stats()

            if schedule is not None:
                print(f"Schedule details for device {device}:")
                print(json.dumps(schedule, indent=2))
            else:
                print(f"Failed to get schedule details for device {device}")

        elif sub_command == "delete":
            if len(args) < 2:
                print("Usage: schedule delete <device>")
                return

            device = args[1]
            # Wrap the empty list like the set path; a bare [] clears the schedule but leaves get returning [] instead of {"schedules": []}.
            success = self.user.set_node_schedule(group_id, None, device, {"schedules": []})
            self.http_api_count += 1
            self._trace_stats()

            if success:
                print(f"Deleted schedule details for device {device}")
            else:
                print(f"Failed to delete schedule details for device {device}")

    def handle_prov_command(self, args, device=None, pop=None, ssid=None, passphrase=None):
        """Provision a BLE device the way the phone app does: discover, open a secure
        session, claim an unclaimed device, prove identity via the `ch_resp` challenge,
        associate to the selected group, push Wi-Fi credentials, then confirm online and
        set the timezone.

        Usage: prov [name_prefix]. Each of device, pop, ssid and passphrase is prompted for when None. Returns True on success.

        @note While it runs, only the new node's pushed shadow updates print; the rest go to -v.
        """
        previous_focus, self.shadow_focus = self.shadow_focus, set()
        try:
            return self._provision(args, device, pop, ssid, passphrase)
        finally:
            self.shadow_focus = previous_focus

    def _provision(self, args, device, pop, ssid, passphrase):
        if not self.selected_group:
            print("Error: No group selected. Use 'select' command first.")
            return False

        # BLE provisioning is opt-in: bootstrap the heavy esp_prov dependency
        # (idf-extra-components clone) only now that `prov` was invoked,
        # so plain app-sim sessions never fetch it. Fail with a clear hint if it's
        # not set up rather than aborting the whole session at startup.
        try:
            prov_ble.ensure_esp_prov()
        except Exception as e:
            print(f"BLE provisioning is not available: {e}")
            return False

        group_id = self.selected_group['group_id']
        name_prefix = args[0] if args else None

        # BLE-bound steps (discovery, session, challenge, Wi-Fi) run in one event
        # loop so the transport/session stays open across them. Cloud calls are
        # synchronous and invoked inline between awaits.
        try:
            node_id = asyncio.run(self._prov_ble_phase(group_id, name_prefix, device, pop, ssid, passphrase))
        except Exception as e:
            print(f"Provisioning failed: {str(e)}")
            return False

        if not node_id:
            return False
        self.shadow_focus.add(node_id)

        # A re-claimed node keeps its node ID, so it can already sit in a subgroup with its own shadow.
        shadow_name = f"params-{group_id}"
        response = self.user.make_api_request('GET', '/v1/groups')
        self.http_api_count += 1
        group = next((g for g in (response.json().get('groups', []) if response else [])
                      if g['group_id'] == group_id), None)
        if group:
            self.selected_group = group
            shadow_name = self._node_shadow_name(group, node_id)

        print(f"\nWaiting for node {node_id} to come online ({shadow_name})...")
        if not self._wait_node_online(node_id, shadow_name):
            print(f"Node {node_id} did not come online in time.")
            return False
        print(f"Node {node_id} is online.")

        if not self._set_node_timezone(group_id, node_id, shadow_name):
            return False

        print(f"\nProvisioning complete for node {node_id} in group {group_id}.")
        self._print_stats()
        return True

    def handle_sidewalk_prov_command(self, args):
        """Provision a Sidewalk device the way the phone app does: claim, write the credentials, the node id and then the claim certificate to the device, associate, write the host timezone to the device, upload its config, wait for it to come online, then write the timezone to the node's params for the cloud.

        The timezone goes to the device over Bluetooth, not as a command: tz is a string, which the radio codec cannot encode, so the to-node message would refuse it. The cloud records the node's timeseries points in the timezone its params hold.

        Usage: sidewalk-prov DEVICE, where DEVICE names a `morpheus admin sidewalk-sim` state.
        """
        if not self.selected_group:
            print("Error: No group selected. Use 'select' command first.")
            return
        if not args:
            print("Usage: sidewalk-prov DEVICE")
            return
        group_id = self.selected_group['group_id']

        try:
            device = SidewalkDeviceSim(state_dir_for(args[0]))
            record = provision_sidewalk(self.user, group_id, device, timezone=self._host_timezone())
        except (OSError, KeyError, ValueError, RuntimeError) as e:
            print(f"Sidewalk provisioning failed: {type(e).__name__}: {e}")
            return
        # claim, initiate and verify per association attempt, config
        self.http_api_count += 2 + 2 * record['assoc_attempts']
        node_id = record['node_id']
        print(f"Associated node {node_id} with group {group_id}.")

        print(f"\nWaiting for node {node_id} to come online...")
        if not self._wait_node_online(node_id, f"params-{group_id}"):
            print(f"Node {node_id} did not come online in time.")
            return
        self._write_sidewalk_cloud_timezone(record)
        print(f"\nProvisioning complete for node {node_id} in group {group_id}.")
        # Refresh the group so `update` finds the node and its transports.
        self.select_home(group_id)
        self._print_stats()

    def _write_sidewalk_cloud_timezone(self, record):
        """Write the host timezone to a provisioned Sidewalk node's params; warns, as setup goes on without it."""
        if not timezone_param(record['config']):
            return
        timezone = self._host_timezone()

        def write():
            return write_timezone(self.user, record['node_id'], f"params-{record['group_id']}", record['config'], timezone,
                                  transport="sidewalk")

        written = write()
        if not written:
            # A session opened before the group existed does not cover its shadow, so reconnect once and retry.
            self.user.mqtt_disconnect_and_wait()
            written = self.user.mqtt_connect() and write()
        if not written:
            print(f"Warning: could not write timezone {timezone} to node {record['node_id']}; its timeseries points are recorded in UTC.")
            return
        self.shadow_ops_count += 1
        self.mqtt_msg_count += 1
        self._trace_stats()
        print(f"Wrote timezone {timezone} to node {record['node_id']}.")

    async def _prov_ble_phase(self, group_id, name_prefix, devname=None, pop=None, ssid=None, passphrase=None):
        """Run the BLE-dependent portion of provisioning. Returns the node_id on
        success, or None if discovery/selection was aborted. Raises on hard failure."""
        # 1. Discover and select, unless the device is already named
        if not devname:
            devname = await self._select_ble_device(name_prefix)
            if not devname:
                return None

        # 2. Connect and establish session at the auto-detected security version
        print(f"\nConnecting to {devname}...")
        tp = await prov_ble.connect(devname)
        try:
            secver, sec_patch_ver = await prov_ble.detect_secver(tp)
            print(f"==== Security Scheme: {secver} ====")
            if secver not in (1, 2):
                pop = ''
            elif pop is None:
                pop = await PromptSession().prompt_async('Proof of Possession required: ', is_password=True)
            sec = prov_ble.make_security(secver, sec_patch_ver, pop)

            print("Establishing session...")
            if not await prov_ble.establish_session(tp, sec):
                raise RuntimeError(
                    'Failed to establish session (check security scheme / proof of possession)'
                )

            # 3. Wi-Fi credentials
            if ssid is None:
                ssid = (await PromptSession().prompt_async('Wi-Fi SSID: ')).strip()
            if passphrase is None:
                passphrase = await PromptSession().prompt_async('Wi-Fi passphrase: ', is_password=True)

            # 4. Assisted claiming, which must finish before ch_resp since it assigns the node ID
            if await prov_ble.has_claim_capability(tp):
                await self._claim_ble_device(tp, sec)

            # 5. Challenge / association
            print("\nInitiating node association...")
            request_id, challenge = self.user.initiate_node_assoc(group_id)
            self.http_api_count += 1
            self._trace_stats()
            if not request_id:
                raise RuntimeError(f'Node association initiate failed: {challenge}')

            print("Requesting signed challenge from device (ch_resp)...")
            sig_hex, node_id = await prov_ble.ch_resp_get_signed(tp, sec, challenge)
            if not node_id:
                raise RuntimeError('Device did not return a node_id from ch_resp')

            verify_result = self.user.verify_node_assoc(group_id, request_id, sig_hex, node_id)
            self.http_api_count += 1
            self._trace_stats()
            if isinstance(verify_result, str):
                raise RuntimeError(f'Node association verify failed: {verify_result}')
            print(f"Associated node {node_id} with group {group_id}.")

            # 6. Send Wi-Fi credentials and wait for connection
            print("\nSending Wi-Fi credentials...")
            if not await prov_ble.send_wifi(tp, sec, ssid, passphrase):
                raise RuntimeError('Device failed to connect to Wi-Fi')
            print("Device connected to Wi-Fi.")
            return node_id
        finally:
            await prov_ble.disconnect(tp)

    async def _select_ble_device(self, name_prefix):
        """Scan, list the matches and ask which one to provision. Returns its name, or None when cancelled."""
        print("Discovering BLE devices...")
        devices = await prov_ble.discover_devices(name_prefix)
        if not devices:
            print("No matching BLE devices found.")
            return None

        print("\n==== Discovered devices ====")
        print('{: >4} {: <33} {}'.format('S.N.', 'Name', 'Address'))
        for i, (name, addr) in enumerate(devices):
            print(f'[{i + 1: >2}] {name: <33} {addr}')

        while True:
            try:
                sel = int(input('Select device by number (0 to cancel): '))
                if sel < 0 or sel > len(devices):
                    raise ValueError
                break
            except ValueError:
                print('Invalid input! Retry')
        if sel == 0:
            print("Cancelled.")
            return None
        return devices[sel - 1][0]

    async def _claim_ble_device(self, tp, sec):
        """Relay the device's assisted claim to the cloud: initiate with its MAC, then exchange its CSR for a certificate."""
        print("\nDevice is unclaimed. Running assisted claiming...")
        try:
            start = await prov_ble.claim_start(tp, sec)
            mac_addr = start['mac_addr']

            try:
                init = self.user.claim_initiate(mac_addr)
            except AssertionError as e:
                # The claim routes exist only on a deployment with claiming enabled, so their CORS preflight fails elsewhere.
                raise RuntimeError(f'{CLAIM_DISABLED_MSG} ({e})') from e
            self.http_api_count += 1
            self._trace_stats()
            if init.status_code == 404:
                raise RuntimeError(f'{CLAIM_DISABLED_MSG} (claim initiate returned 404)')
            if init.status_code not in (200, 201):
                raise RuntimeError(f'Claim initiate failed ({init.status_code}): {init.text}')
            node_id = init.json()['node_id']
            print(f"Cloud assigned node ID {node_id} to MAC {mac_addr}.")

            csr, capabilities = await prov_ble.claim_init(tp, sec, node_id)

            resp = self.user.claim_verify(mac_addr, csr, capabilities=capabilities)
            self.http_api_count += 1
            self._trace_stats()
            if resp.status_code != 201:
                raise RuntimeError(f'Claim verify failed ({resp.status_code}): {resp.text}')

            await prov_ble.claim_verify(tp, sec, resp.json()['certificate'], self.settings.iot_endpoint)
        except Exception:
            await prov_ble.claim_abort(tp, sec)
            raise
        print(f"Claimed node {node_id}.")

    def _wait_node_online(self, node_id, shadow_name, timeout=60, interval=5):
        """Poll the node's named shadow until its reported state shows online: true."""
        self.user.subscribe_to_named_shadows(node_id, [shadow_name])
        self.shadow_ops_count += 1
        self.mqtt_msg_count += 3
        self._trace_stats()

        deadline = time.time() + timeout
        while time.time() < deadline:
            if self.user.read_shadow(node_id, shadow_name):
                self.shadow_ops_count += 1
                self.mqtt_msg_count += 1
                try:
                    shadow = self.user.read_shadow_queue(timeout=interval)
                except Empty:
                    shadow = None
                reported = (shadow or {}).get('state', {}).get('reported', {})
                if reported.get('online') is True:
                    self._trace_stats()
                    return True
            time.sleep(interval)
        return False

    def _set_node_timezone(self, group_id, node_id, shadow_name):
        """Set the node's timezone to the host IANA zone, at its config's esp.param.tz."""
        cfg = self.user.get_node_config(group_id, "", node_id)
        self.http_api_count += 1
        self._trace_stats()
        if not cfg:
            print("Failed to fetch node config for timezone update.")
            return False

        found = timezone_param(cfg)
        if not found:
            print("Warning: Node has no esp.param.tz parameter; skipping timezone update.")
            return True
        svc_name, param_name = found
        tz = self._host_timezone()

        print(f"\nSetting timezone {tz} ({svc_name}.{param_name})...")
        if not write_timezone(self.user, node_id, shadow_name, cfg, tz):
            print("Failed to publish timezone update.")
            return False
        self.shadow_ops_count += 1
        self.mqtt_msg_count += 1
        self._trace_stats()

        # Verify the value lands in the reported shadow state.
        deadline = time.time() + 30
        while time.time() < deadline:
            if self.user.read_shadow(node_id, shadow_name):
                try:
                    shadow = self.user.read_shadow_queue(timeout=5)
                except Empty:
                    shadow = None
                reported = (shadow or {}).get('state', {}).get('reported', {})
                if reported.get(svc_name, {}).get(param_name) == tz:
                    print(f"Timezone confirmed: {svc_name}.{param_name} = {tz}")
                    return True
            time.sleep(5)
        print("Timezone update was not reflected in the shadow in time.")
        return False

    def _host_timezone(self):
        """Best-effort IANA timezone name for the host."""
        tz_env = os.environ.get('TZ')
        if tz_env:
            return tz_env
        localtime = pathlib.Path('/etc/localtime')
        if localtime.is_symlink():
            target = os.readlink(localtime)
            if 'zoneinfo/' in target:
                return target.split('zoneinfo/')[-1]
        # Fall back to the local tzname abbreviation.
        return datetime.datetime.now().astimezone().tzname() or 'UTC'
