# Admin Dashboard

**Tech stack:** React 19 + Vite + TanStack Router + Zustand + React Query + AWS SDK + Tailwind CSS

**Terminology:** "Nodes" and "Node ID" throughout (matching ESP RainMaker Neo specs). "Thing" only in internal code/AWS SDK calls.

## Key design decisions

1. **Firmware version, model and platform are read from an ESP app image's header and locked in the upload form, so a tag set through the dashboard cannot contradict the binary.**
2. **OTA job search reads the whole job list in the browser and filters it there, because AWS IoT `ListJobs` has no name or thing filter.** Rejected: a searchable job table in the backend, kept in step with AWS IoT Jobs: a table, a Lambda and an API to save a few list calls per search. Revisit when a deployment nears 10,000 jobs.

## Route Structure

The route tree is declared once; the router, the sidebar and the breadcrumbs are
all projected from that one declaration.

```
/                                    — redirects to /login
/login, /forgot-password, /set-password, /logout
/error, /oauth-preview
/static/terms-of-use, /static/privacy-policy   — public, render without runtime config

/home                                — redirects to /home/node-management/nodes
  /home/node-management
    /nodes                           — Node list
      /$thingName                    — Node details; redirects to /overview
        /overview  /tags  /attributes  /ota-jobs
    /node-groups                     — Node Group list
      /new                           — Create group
      /$groupName                    — redirects to /nodes
        /nodes  /ota-jobs
    /register                        — Registration jobs
      /new                           — Register nodes (single + bulk)
    /generate                        — Generate nodes
  /home/ota                          — redirects to /home/ota/images
    /images                          — OTA images
      /new                           — Upload OTA image
    /jobs                            — OTA jobs
      /new                           — Create OTA job
      /$jobId                        — redirects to /overview
        /overview  /nodes
  /home/settings                     — redirects to /voice-assistants
    /voice-assistants                — redirects to /alexa
      /alexa  /gva
    /push-notifications
    /post-deployment
  /home/account-settings             — /profile, /preferences, /password
```

## Nodes Page

**Default columns:** Node ID, Status (with "since" timestamp), Groups (linked to group detail)

**Hidden columns (toggle via Columns):** Device Type, Model, Firmware, Thing Type

**Status column:** Merged status + timestamp. Prefers `connectivity` data (AWS IoT Core real-time, if indexing enabled) over iparams shadow `online` field. Shows colored dot (green=online, gray=offline) with "since <date>" below.

**Status filter dropdown:** All / Online / Offline — appends to SearchIndex query.

**Freshness:** the list is asked from AWS IoT again on every visit, filter change and search, also when the same Node ID is searched again; a cached page is shown only until the new answer arrives.

**Detail page tabs:**
- **Overview** — Node ID, ARN, Online Status, Last Status Update, Groups (linked)
- **Tags** — Admin/Device/User tags in tables with Key, Value, Last Updated columns. Collapsible raw JSON.
- **Attributes** — IoT Thing attributes (currently only `group_id`)
- **OTA Jobs** — Job execution history with status badges

**Advanced search:**
- Predefined fields: Created By, Registered From, Registration Batch, Device Model, Device Type, Firmware Version, Online Status, Room, User Location
- Custom tag support: type any tag key → pick source (Admin/Device/User) → shadow path auto-constructed
- Value suggestions: via `GetBucketsAggregation` (graceful fallback if no IAM permission)

**API calls:** `SearchIndexCommand` (primary, returns shadow + connectivity inline), `ListThingsCommand` (fallback), `DescribeThingCommand`, `GetBucketsAggregationCommand` (value suggestions, graceful fallback)

## Node Groups Page

**List columns:** Group Name, Description, Parent Group, ARN (hidden by default), Delete action

**Search:** Uses `SearchIndex` on `AWS_ThingGroups` index as primary search method (falls back to `ListThingGroupsCommand` if indexing unavailable). Supports both simple name search and advanced search with fields: Group Name, Description, Parent Group. Value suggestions via `GetBucketsAggregation`.

**Detail page:**
- **Overview section** — ARN, Description (editable inline via `UpdateThingGroup` with error feedback), Created date, Parent Group (linked with hierarchy breadcrumb), Child Groups (linked), Node count
- **Node list** — with add/remove functionality, "Load more" only shown when more pages exist

**API calls:** `SearchIndexCommand` (primary, `AWS_ThingGroups` index), `ListThingGroupsCommand` (fallback), `GetBucketsAggregationCommand` (value suggestions), `DescribeThingGroupCommand`, `ListThingsInThingGroupCommand`, `AddThingToThingGroupCommand`, `RemoveThingFromThingGroupCommand`, `UpdateThingGroupCommand`

## OTA Pages

Images and jobs are separate pages (`/home/ota/images`, `/home/ota/jobs`), each
with a create route, and a job detail page with **Overview** and **Nodes** tabs.

**Shows:**
- OTA images: Name, Size, Uploaded date; upload via `/images/new`
- OTA jobs: Job ID, Status, Created At; create via `/jobs/new`
- Job detail: Overview (job config + Device Metrics chart) and per-node execution status

On upload, the selected file's ESP app-image header (`esp_image_header_t` +
`esp_app_desc_t` at fixed offset 0x20) is parsed in the browser: firmware
version, model (project name) and platform (from `chip_id`) fill their form
fields and each filled field is then **locked** (read-only, lock icon, "Read
from the firmware image"). The binary is the source of truth, so a tag can never
contradict the image it describes and no mismatch warning or override is needed.
Selecting a different file re-fills the locked fields and clears any the new
image does not report.

| Field | Source |
|---|---|
| version, model, platform | Image header — filled and locked whenever present |
| type | Admin-owned — not in the image header |
| name | Admin-owned — always typed, never derived from the file name; a tooltip recommends a unique one (it identifies the image when creating an OTA job) |

Non-ESP files (`.hex`, `.elf`, MCU images) skip extraction silently and leave
every field editable. Node/device *type* is not extractable — it is set at
runtime by the firmware (`esp_rmaker_node_init`), not stored in the image header.

**Search (OTA jobs):** one box with a field picker, run on Enter, over all jobs and not only the loaded page. It combines with the Status, Node group and Job Mode dropdowns.

| Field | Matches | AWS calls per result page |
|---|---|---|
| Name / ID | Jobs whose name contains the text, in any case; a pasted `AFR_OTA-…` job ID also matches | 1 `ListJobs` per 250 jobs read, until one match beyond the page is found or the list ends |
| Node ID | Jobs sent to exactly that Node ID; an unknown node, or text that cannot be a Node ID, shows no jobs | The same, plus 1 `ListJobExecutionsForThing` per 250 jobs of that node |

While a shown job is still active the page repeats the read every 10 s, as the unfiltered list does. A search over 10,000 jobs needs 40 `ListJobs` calls against a limit of 10 per second (see [limits](../limits.md)).

**API calls:** `ListObjectsV2Command` (S3), `ListJobsCommand`, `ListJobExecutionsForThingCommand`, `DescribeJobCommand`, `CreateJobCommand`, `CreateStreamCommand`


## Known gaps


### Already Accessible (No IAM Changes Needed)

| Feature                                                    | Data Source                                                            | Notes                                                  |
| ---------------------------------------------------------- | ---------------------------------------------------------------------- | ------------------------------------------------------ |
| **Add/remove things from groups** in thing detail view     | `iot:AddThingToThingGroup`, `iot:RemoveThingFromThingGroup`            | Permission exists, partially wired                     |
| **Alexa/GVA integration config**                           | `/v1/integrations/alexa\|gva/configuration`                            | Voice assistant setup                                  |
| **Cancel OTA job**                                         | `iot:CancelJob`                                                        | Permission exists, not wired up                        |
| **Connectivity details**                                   | `SearchIndex` connectivity fields                                      | `connected`, `disconnectReason`, `timestamp`           |
| **DescribeThing extra fields**                             | `iot:DescribeThing`                                                    | thingId, billingGroupName, defaultClientId, version    |
| **Device telemetry charts**                                | `GET /v1/.../timeseries/raw\|latest\|aggregates`                       | Historical + real-time sensor data                     |
| **Download firmware binary**                               | `s3:GetObject` on `ota/*`                                              | Permission exists, not wired up                        |
| **Firmware file ETag/hash**                                | `s3:ListObjectsV2`                                                     | Content integrity verification                         |
| **Full iparams shadow display**                            | `SearchIndex` returns full shadow JSON                                 | Currently only selected fields shown                   |
| **Group automations/schedules**                            | `GET /v1/groups/{groupId}/service/{serviceName}`                       | Group-level service configs                            |
| **Job process details**                                    | `iot:DescribeJob` jobProcessDetails                                    | Detailed queue/in-progress/success/fail/timeout counts |
| **Job timeout & abort config**                             | `iot:DescribeJob`                                                      | Currently not displayed                                |
| **Mobile push platform management**                        | `POST/GET/PUT/DELETE /v1/admin/app-platforms`                          | APNS + GCM credential management                       |
| **Node registration UI** (single + bulk + status tracking) | `POST /v1/admin/nodes`, `POST/GET /v1/admin/nodes/registration-jobs/*` | Full CRUD for device provisioning                      |
| **Node service details**                                   | `GET /v1/.../nodes/{nodeId}/{serviceName}`                             | Device-reported service params                         |
| **Node's ESP RainMaker Neo group membership**                           | `GET /v1/admin/nodes/{nodeId}/groups`                                  | Shows group + subgroup IDs                             |
| **ESP RainMaker Neo group hierarchy**                                   | `GET /v1/groups`                                                       | Groups + subgroups + capabilities + Matter config      |
| **Sharing management**                                     | `GET /v1/sharing-requests/received`, accept/reject                     | Admin view of pending shares                           |

### Requires IAM Changes

| Feature                                  | Missing Permission              | Change Needed                                                                             |
| ---------------------------------------- | ------------------------------- | ----------------------------------------------------------------------------------------- |
| ~~Edit group description~~               | ~~`iot:UpdateThingGroup`~~      | **Done** — Added to `AdminDeviceUsersRole`, dashboard shows error feedback                |
| ~~Value suggestions in filters~~         | ~~`iot:GetBucketsAggregation`~~ | **Done** — Added to `AdminDeviceUsersRole`, works for both Things and ThingGroups indices |
| Index additional shadow names            | Fleet Indexing config           | Update `namedShadowNames` filter                                                          |
| List named shadows per device            | `iot:ListNamedShadowsForThing`  | Add to `AdminDeviceUsersRole`                                                             |
| Read any named shadow (not just iparams) | `iot:GetThingShadow`            | Add to `AdminDeviceUsersRole`                                                             |
| Scope admin access to specific groups    | Resource conditions             | Add IAM conditions / scoped policies                                                      |
| Update device shadow from dashboard      | `iot:UpdateThingShadow`         | Add to `AdminDeviceUsersRole`                                                             |

### Requires CDK Infrastructure Changes

| Feature                                               | Change                                                                      | Impact                                                                                       |
| ----------------------------------------------------- | --------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------- |
| ~~Group search by substring, list with descriptions~~ | ~~Add `thingGroupIndexingConfiguration: { thingGroupIndexingMode: "ON" }`~~ | **Done** — Dashboard uses `SearchIndex` on `AWS_ThingGroups` with `listThingGroups` fallback |
| Reliable online/offline status                        | Add `thingConnectivityIndexingMode: "STATUS"`                               | Dashboard already handles gracefully                                                         |
- **Reliable online/offline status** needs
  `thingConnectivityIndexingMode: "STATUS"` on the fleet-indexing configuration.
  Until then the dashboard prefers `connectivity` data when present and falls
  back to the `iparams` shadow's `online` field.
- **Only the `iparams` named shadow is readable.** `AdminDeviceUsersRole` holds
  no `iot:GetThingShadow` or `iot:ListNamedShadowsForThing`, and fleet indexing
  filters `namedShadowNames` to `iparams`, so other named shadows
  (`params-<group>`, `notify`, …) are not visible here.
- **Admin access is not scoped to specific groups.** A admin sees the
  whole fleet; per-group scoping would need IAM resource conditions.
- **Shadows are read-only from the dashboard** — no `iot:UpdateThingShadow`.
