// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// maxDeviceFanout bounds the concurrent per-node reads. Each device costs one DynamoDB read
// plus one shadow read, so the cap keeps a large home from saturating the Lambda's
// connection pool while still finishing well inside the function timeout.
const maxDeviceFanout = 10

// configService names the node_details service column holding node config; going through the
// service keeps the column name from drifting away from the REST API's.
var configService = config.NewConfigService()

// DeviceInfo is one device in a ListDevices response: where it sits, what it is, and what it
// is currently doing.
type DeviceInfo struct {
	NodeID        string                 `json:"node_id"`
	GroupID       string                 `json:"group_id"`
	GroupName     string                 `json:"group_name,omitempty"`
	SubgroupIDs   []string               `json:"subgroup_ids,omitempty"`
	SubgroupNames []string               `json:"subgroup_names,omitempty"`
	Name          string                 `json:"name,omitempty"`
	Type          string                 `json:"type,omitempty"`
	Model         string                 `json:"model,omitempty"`
	FWVersion     string                 `json:"fw_version,omitempty"`
	Connected     bool                   `json:"connected"`
	Params        map[string]interface{} `json:"params,omitempty"`
	// Spec is what may be *written*, as parameter id to what it accepts. Params above is the
	// reported shadow — current values — and a device can report a parameter its config never
	// declared, so the two are not interchangeable: only Spec is authoritative for a write, and
	// it is built from the same NodeCfg that set_params validates against. Telling a model about
	// a parameter here and then refusing it would be worse than saying nothing at all.
	Spec   map[string]map[string]string `json:"spec,omitempty"`
	Config map[string]interface{}       `json:"config,omitempty"`
	// Error records a per-device read failure. One unreachable device must not blind the
	// caller to the rest of the home, so the row is returned with whatever was resolved.
	Error string `json:"error,omitempty"`
	// cfg is Config parsed, kept so the type filter and the summary row do not parse it again.
	cfg *config.NodeCfg
}

// Row shapes a ListDevices page can carry. Full is the default because set_params needs the
// spec; summary is the opt-in for inventory questions on a large home.
const (
	detailFull    = "full"
	detailSummary = "summary"
)

const (
	defaultPageSize = 20
	maxPageSize     = 50
	// maxPageBytes also ends a page, so a page of large rows still fits an MCP client's
	// tool-result limit. A client that truncates the reply hides the cursor with it, and the
	// model then never asks for the next page.
	maxPageBytes = 40 << 10
)

// DeviceFilter narrows a ListDevices call. Every field is optional and all of them combine.
type DeviceFilter struct {
	NodeIDs    []string
	GroupID    string
	SubgroupID string
	Name       string
	Type       string
	Fields     string
	Detail     string
	// PageSize caps the rows in one page; zero means the default. StartKey is the next_key of
	// the previous page.
	PageSize int
	StartKey string
}

// DevicePage is one page of a ListDevices call. The paging fields are declared before the rows
// so they lead the encoded reply and survive a client that cuts a long reply short.
type DevicePage struct {
	// Total is set only when it is known without reading every device: always when no name or
	// type filter applies, otherwise only when one page covered every candidate.
	Total   *int   `json:"total,omitempty"`
	Count   int    `json:"count"`
	NextKey string `json:"next_key,omitempty"`
	// Devices stay encoded: each row is measured against the byte budget as it is shaped, and
	// encoding it once there spares a second pass over the page when the reply is sent.
	Devices []json.RawMessage `json:"devices"`
}

// ListDevices resolves the caller's devices and returns one page of them, ordered by node ID so
// that a page boundary is stable across calls.
//
// Devices are read only as the page fills. Each one costs a DynamoDB read and a shadow read, so
// without a name or type filter a page reads exactly the devices it returns, and with one it
// stops reading as soon as the page is full.
func ListDevices(rmngCtx *rmngctx.RmngContext, filter DeviceFilter) (DevicePage, error) {
	detail, limit, err := pageOptions(filter.Detail, filter.PageSize)
	if err != nil {
		return DevicePage{}, err
	}

	index, err := buildNodeIndex(rmngCtx, filter.GroupID)
	if err != nil {
		return DevicePage{}, err
	}

	candidates, err := selectCandidates(index, filter)
	if err != nil {
		return DevicePage{}, err
	}

	// A lower bound rather than an exact match, so a device removed between two pages does not
	// strand the caller on a cursor that no longer exists.
	start := sort.SearchStrings(candidates, filter.StartKey)

	read := func(nodeIDs []string) ([]DeviceInfo, error) {
		devices, _, _, err := parallel.ProcessParallel(rmngCtx.Context, nodeIDs,
			func(_ context.Context, nodeID string) (DeviceInfo, error) {
				return readDevice(rmngCtx, nodeID, index[nodeID]), nil
			},
			parallel.ParallelOptions{MaxRoutines: maxDeviceFanout})
		if rmngCtx.Context.Err() != nil {
			return nil, err
		}
		if err != nil {
			rlog.Warn(rmngCtx).Err(err).Msg("skipping devices whose read panicked")
		}
		// A panicked read leaves a zero DeviceInfo in its slot.
		return slices.DeleteFunc(devices, func(device DeviceInfo) bool { return device.NodeID == "" }), nil
	}
	row := func(device DeviceInfo) (json.RawMessage, bool, error) {
		if !deviceMatches(device, filter) {
			return nil, false, nil
		}
		encoded, err := shapeDevice(device, filter.Fields, detail)
		return encoded, true, err
	}
	fill, err := fillPage(candidates[start:], limit, read, row)
	if err != nil {
		return DevicePage{}, err
	}

	next := start + fill.consumed
	page := DevicePage{Count: len(fill.rows), Devices: fill.rows}
	if next < len(candidates) {
		page.NextKey = candidates[next]
	}
	if total, known := knownTotal(filter, len(candidates), start, next, page.Count); known {
		page.Total = &total
	}

	rlog.Info(rmngCtx).Str("group_id", filter.GroupID).Str("subgroup_id", filter.SubgroupID).
		Int("node_ids", len(filter.NodeIDs)).Str("name", filter.Name).Str("type", filter.Type).
		Str("fields", filter.Fields).Str("detail", detail).Int("page_size", limit).Str("start_key", filter.StartKey).
		Int("candidates", len(candidates)).Int("read", fill.read).Int("returned", page.Count).Int("bytes", fill.bytes).
		Str("next_key", page.NextKey).Msg("list_devices page")
	return page, nil
}

// pageFill is what fillPage produced: the rows, how far along the candidates it got, and what
// that cost.
type pageFill struct {
	rows []json.RawMessage
	// consumed counts the candidates examined, matched or not; the next page starts there.
	consumed int
	// read counts the devices fetched: the DynamoDB and shadow cost of this page.
	read  int
	bytes int
}

// fillPage walks candidates in order until the page holds limit rows or maxPageBytes, whichever
// comes first. Devices are read in batches no larger than the room left in the page, so a page
// never reads a device it could not return; a filter that drops most devices costs more batches,
// not more reads.
//
// The first row always goes in, so a single oversized device cannot stall paging. A batch cut
// short by the byte budget has read a few devices past the page; that is the price of reading
// in parallel, and rare, since it takes rows of many kilobytes.
func fillPage(candidates []string, limit int,
	read func(nodeIDs []string) ([]DeviceInfo, error),
	row func(DeviceInfo) (encoded json.RawMessage, keep bool, err error),
) (pageFill, error) {
	fill := pageFill{rows: []json.RawMessage{}}
	for fill.consumed < len(candidates) && len(fill.rows) < limit {
		batch := candidates[fill.consumed:min(fill.consumed+limit-len(fill.rows), len(candidates))]
		devices, err := read(batch)
		if err != nil {
			return pageFill{}, err
		}
		fill.read += len(batch)

		for _, device := range devices {
			encoded, keep, err := row(device)
			if err != nil {
				return pageFill{}, err
			}
			if !keep {
				fill.consumed++
				continue
			}
			size := len(encoded) + 1 // the separator the page's encoding adds
			if len(fill.rows) > 0 && fill.bytes+size > maxPageBytes {
				return fill, nil
			}
			fill.rows = append(fill.rows, encoded)
			fill.bytes += size
			fill.consumed++
		}
	}
	return fill, nil
}

// pageOptions resolves the row shape and page size, clamping the size rather than rejecting it
// so that an over-eager limit still gets an answer.
func pageOptions(detail string, limit int) (string, int, error) {
	switch detail {
	case "":
		detail = detailFull
	case detailFull, detailSummary:
	default:
		return "", 0, guidancef("detail must be %q or %q", detailFull, detailSummary)
	}
	if limit <= 0 {
		limit = defaultPageSize
	}
	return detail, min(limit, maxPageSize), nil
}

// knownTotal reports the number of matching devices when that costs no further reads. Without a
// name or type filter every candidate matches; with one, the count is only known when this page
// started at the beginning and reached the end.
func knownTotal(filter DeviceFilter, candidates, start, next, returned int) (int, bool) {
	if filter.Name == "" && filter.Type == "" {
		return candidates, true
	}
	if start == 0 && next == candidates {
		return returned, true
	}
	return 0, false
}

// shapeDevice encodes one row: fields wins over detail.
func shapeDevice(device DeviceInfo, fields, detail string) (json.RawMessage, error) {
	if fields == "" && detail == detailSummary {
		return json.Marshal(summarizeDevice(device))
	}
	row, err := deviceToMap(device)
	if err != nil {
		return nil, err
	}
	return json.Marshal(projectFields(row, fields))
}

// deviceNotFoundError explains an unreachable node in terms the model can act on: the node is
// either not the caller's or not in the group they named.
func deviceNotFoundError(nodeID, groupID string) error {
	if groupID != "" {
		return guidancef("device %s is not in group %s — call list_devices without filters to see the devices you can reach", nodeID, groupID)
	}
	return guidancef("device %s does not exist or you do not have access to it", nodeID)
}

// selectCandidates narrows the caller's reachable nodes to those the filter can exclude
// without any per-node I/O.
func selectCandidates(index nodeIndex, filter DeviceFilter) ([]string, error) {
	if len(filter.NodeIDs) > 0 {
		for _, nodeID := range filter.NodeIDs {
			if _, ok := index[nodeID]; !ok {
				return nil, deviceNotFoundError(nodeID, filter.GroupID)
			}
		}
		nodeIDs := collections.Unique(filter.NodeIDs)
		// Sorted like the unfiltered list, since the page cursor is a position in this order.
		slices.Sort(nodeIDs)
		return withinSubgroup(nodeIDs, index, filter.SubgroupID), nil
	}

	all := make([]string, 0, len(index))
	for nodeID := range index {
		all = append(all, nodeID)
	}
	sort.Strings(all)
	return withinSubgroup(all, index, filter.SubgroupID), nil
}

func withinSubgroup(nodeIDs []string, index nodeIndex, subgroupID string) []string {
	if subgroupID == "" {
		return nodeIDs
	}
	kept := make([]string, 0, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		if slicesContain(index[nodeID].SubgroupIDs, subgroupID) {
			kept = append(kept, nodeID)
		}
	}
	return kept
}

// readDevice fetches one device's config and reported shadow. Both reads are best effort:
// a node registered but never connected has neither, and must still be listed.
func readDevice(rmngCtx *rmngctx.RmngContext, nodeID string, placement NodePlacement) DeviceInfo {
	device := DeviceInfo{
		NodeID:        nodeID,
		GroupID:       placement.GroupID,
		GroupName:     placement.GroupName,
		SubgroupIDs:   placement.SubgroupIDs,
		SubgroupNames: placement.SubgroupNames,
	}

	nodeDetails, err := node_details_db.NewNodeDetailsDB(rmngCtx).GetNodeDetails(nodeID)
	if err != nil {
		device.Error = "failed to read device configuration"
	} else if nodeDetails != nil {
		if cfgData, err := nodeDetails.GetServiceData(configService.GetName()); err == nil && cfgData != nil {
			applyConfig(&device, cfgData)
		}
	}

	// Handing over the group and subgroups the index already resolved spares getShadowName a second read of this node's row, once per device in the list.
	target := node.NewNode(nodeID)
	target.SetNodesGroups(group_node_db.NodesGroups{Group: placement.GroupID, SubGroups: placement.SubgroupIDs})

	shadow, err := target.ReadFromReportedShadow(rmngCtx)
	if err != nil {
		if device.Error == "" {
			device.Error = "failed to read device state"
		}
		return device
	}
	device.Connected = node.ShadowOnline(shadow)
	device.Params = shadow.Params
	return device
}

func applyConfig(device *DeviceInfo, cfgData interface{}) {
	var asMap map[string]interface{}
	if err := utils.ConvertAnyToAny(cfgData, &asMap); err == nil {
		device.Config = asMap
	}
	nodeCfg, err := config.ToNodeCfg(cfgData)
	if err != nil {
		return
	}
	device.cfg = &nodeCfg
	device.Spec = nodeCfg.ParamSpec()
	device.Name = nodeCfg.Info.Name
	device.Type = nodeCfg.Info.Type
	device.Model = nodeCfg.Info.Model
	device.FWVersion = nodeCfg.Info.FWVersion
}

// --- filtering ---

func deviceMatches(device DeviceInfo, filter DeviceFilter) bool {
	if filter.Name != "" && !matchesDeviceName(device, filter.Name) {
		return false
	}
	if filter.Type != "" && !matchesDeviceType(device, filter.Type) {
		return false
	}
	return true
}

// matchesDeviceName matches anything a user might call a device by: the per-device Name
// parameter they see in the app, the node's own name from its config, the device key inside the
// node, and the node id itself.
//
// The node id is in that list deliberately. A rmng node id is an arbitrary string with no
// distinguishing shape, so a model handed "node_switch" cannot tell an id from a name and puts
// it in whichever argument the tool text nudges it towards — which is name, since that is what
// resolves what the user said. Excluding ids here does not teach it the difference; it just
// turns a resolvable request into an empty result, which then gets reported to the user as
// "that device does not exist". Matching them costs a substring compare.
func matchesDeviceName(device DeviceInfo, wanted string) bool {
	if containsFold(device.NodeID, wanted) {
		return true
	}
	if containsFold(device.Name, wanted) {
		return true
	}
	for deviceName, deviceParams := range device.Params {
		if containsFold(deviceName, wanted) {
			return true
		}
		params, ok := deviceParams.(map[string]interface{})
		if !ok {
			continue
		}
		if name, ok := params["Name"].(string); ok && containsFold(name, wanted) {
			return true
		}
	}
	return false
}

func matchesDeviceType(device DeviceInfo, wanted string) bool {
	if containsFold(device.Type, wanted) {
		return true
	}
	if device.cfg == nil {
		return false
	}
	for _, cfgDevice := range device.cfg.Devices {
		if containsFold(cfgDevice.Type, wanted) {
			return true
		}
	}
	return false
}

func containsFold(haystack, needle string) bool {
	return haystack != "" && strings.Contains(strings.ToLower(haystack), strings.ToLower(strings.TrimSpace(needle)))
}

// --- summary rows ---

// summaryRow is a compact list_devices row: what an inventory answer and the next tool call
// need, and nothing a model has to scroll past. Name is what the user calls the device; Device
// is the config id that set_params is addressed by.
type summaryRow struct {
	NodeID        string   `json:"node_id"`
	GroupID       string   `json:"group_id"`
	Name          string   `json:"name,omitempty"`
	Device        string   `json:"device,omitempty"`
	Type          string   `json:"type,omitempty"`
	Connected     bool     `json:"connected"`
	SubgroupNames []string `json:"subgroup_names,omitempty"`
	// Devices is listed only when the node hosts more than one.
	Devices []deviceSummary `json:"devices,omitempty"`
	Error   string          `json:"error,omitempty"`
}

// deviceSummary is one device inside a node, as a summary row lists it.
type deviceSummary struct {
	Device string `json:"device"`
	Name   string `json:"name,omitempty"`
	Type   string `json:"type,omitempty"`
}

func summarizeDevice(device DeviceInfo) summaryRow {
	row := summaryRow{
		NodeID:        device.NodeID,
		GroupID:       device.GroupID,
		Name:          device.Name,
		Type:          device.Type,
		Connected:     device.Connected,
		SubgroupNames: device.SubgroupNames,
		Error:         device.Error,
	}
	devices := deviceSummaries(device)
	if len(devices) > 0 {
		row.Device = devices[0].Device
		if devices[0].Name != "" {
			row.Name = devices[0].Name
		}
	}
	if len(devices) > 1 {
		row.Devices = devices
	}
	return row
}

// deviceSummaries lists the devices a node's config declares, each with the Name parameter the
// user sees in the app when the device reports one.
func deviceSummaries(device DeviceInfo) []deviceSummary {
	if device.cfg == nil {
		return nil
	}
	summaries := make([]deviceSummary, 0, len(device.cfg.Devices))
	for _, cfgDevice := range device.cfg.Devices {
		summary := deviceSummary{Device: cfgDevice.ID, Type: cfgDevice.Type}
		if params, ok := device.Params[cfgDevice.ID].(map[string]interface{}); ok {
			summary.Name, _ = params["Name"].(string)
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

// --- field projection ---

func deviceToMap(device DeviceInfo) (map[string]interface{}, error) {
	var row map[string]interface{}
	if err := utils.ConvertAnyToAny(device, &row); err != nil {
		return nil, err
	}
	return row, nil
}

// projectFields keeps only the requested keys. A field with dots is a path into the row
// (params.Light.Power) and is returned under the path it was asked for, so the caller can
// match request to response without re-walking the structure.
func projectFields(row map[string]interface{}, fields string) map[string]interface{} {
	requested := SplitIDs(fields)
	if len(requested) == 0 {
		return row
	}

	projected := make(map[string]interface{}, len(requested))
	for _, field := range requested {
		if value := lookupPath(row, field); value != nil {
			projected[field] = value
		}
	}
	// error is never projected away: without it a record whose read failed is indistinguishable
	// from a device that is genuinely offline, and the model reports the wrong thing.
	if value, present := row["error"]; present {
		projected["error"] = value
	}
	return projected
}

func lookupPath(row map[string]interface{}, path string) interface{} {
	var current interface{} = row
	for _, segment := range strings.Split(path, ".") {
		asMap, ok := current.(map[string]interface{})
		if !ok {
			return nil
		}
		if current, ok = asMap[segment]; !ok {
			return nil
		}
	}
	return current
}

// --- helpers ---

func slicesContain(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
