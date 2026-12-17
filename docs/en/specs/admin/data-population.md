# Data Population

This page is a **contributor walkthrough**, not a specification: it shows how a
fresh deployment is seeded with enough data for the admin dashboard to have
something to display, using the repository's own simulators and integration-test
harness. For the contracts behind each step, follow the links to the specs.

## Step 1: Create admin user

Configured in `~/.espressif/rainmaker-neo/morpheus/test_config.<account-id>-<region>.json`:
```json
{
  "users": [
    {
      "name": "admin@example.com",
      "password": "<strong-password>",
      "admin": true
    }
  ]
}
```

`esp-morpheus admin test-data setup` creates this user, registering it in the admin Cognito pool. See [Authentication and Permissions](authentication.md) for what admin-pool membership buys.

## Step 2: Register nodes

```python
# Single node
admin_user.register_node(device,
    admin_group_names=["my-group"],
    tags=["env:prod", "created_by:admin"])

# Bulk (CSV in S3: node_id,cert,admin_groups)
resp = admin_user.bulk_register_nodes(s3_path,
    admin_group_names=["batch-1"],
    tags=["env:staging"])
request_id = resp.get("request_id")

# Poll status
status = admin_user.get_bulk_register_status(request_id)
```

## Step 3: Associate nodes with user groups

```python
# Regular user creates group
group_id = group_api.create_group("My Group")

# Device connects MQTT, user confirms association
user.do_user_node_assoc(device, group_id)
device.wait_for_group_info()
```

## Step 4: Device publishes shadow data

Once connected, the device publishes to `$aws/things/{thingName}/shadow/name/iparams/update` with reported state. This populates the `iparams` shadow, which fleet indexing picks up and makes available to `SearchIndex` — see [Indexed Parameters](../device_management.md) for the document shape and [Fleet Indexing](fleet-indexing.md) for what is indexed.

## Step 5: Dashboard reads data

1. Admin signs in via Admin Cognito Pool
2. Gets AWS credentials via Identity Pool (`AdminDeviceUsersRole`)
3. Calls AWS IoT SDK directly: `SearchIndex`, `ListThings`, `DescribeThingGroup`, `ListJobs`, etc.
4. Calls ESP RainMaker Neo APIs via API Gateway for admin-specific operations

## Where each piece lives

| File                                   | Purpose                                                                                      |
| -------------------------------------- | -------------------------------------------------------------------------------------------- |
| `cli/src/esp_morpheus/sims/app.py`     | App simulator (`esp-morpheus app-sim`)                                                       |
| `cli/src/esp_morpheus/sims/device.py`  | Device simulator (`esp-morpheus device-sim`): MQTT connect, shadow publish                   |
| `test/itest/conftest.py`               | Admin user fixture (`_init_admin_user()`, `admin_user`)                                |
| `test/itest/test_admin.py`             | Admin auth, role assumption, group/subgroup access                                           |
| `test/itest/test_node_registration.py` | Single & bulk registration with admin groups and tags                                        |
| `cli/src/esp_morpheus/sdk/user.py`     | `register_node()`, `bulk_register_nodes()`, `assume_role_scoped()`, `admin_get_node_groups()` |
