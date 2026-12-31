// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/timeseries_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/timeseries"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

type TSStreamProcessor struct {
	timeseriesDB *timeseries_db.TimeseriesDB
	processor    *timeseries.TimeseriesProcessor
	rmngCtx      *rmngctx.RmngContext
}

type ProcessingMetrics struct {
	ProcessingTimeMs  int64  `json:"processing_time_ms"`
	ConversionTimeMs  int64  `json:"conversion_time_ms"`
	AggregationTimeMs int64  `json:"aggregation_time_ms"`
	BatchSize         int    `json:"batch_size,omitempty"`
	BatchTimeMs       int64  `json:"batch_time_ms,omitempty"`
	FailedRecords     int    `json:"failed_records,omitempty"`
	EventType         string `json:"event_type"`
}

func NewTSStreamProcessor() *TSStreamProcessor {
	// Create system user context for database operations
	systemActor := utils.NewSystemActor()
	rmngCtx := rmngctx.NewRmngContext(systemActor)

	return &TSStreamProcessor{
		timeseriesDB: timeseries_db.NewTimeseriesDB(rmngCtx),
		processor:    timeseries.NewTimeseriesProcessor(rmngCtx),
		rmngCtx:      rmngCtx,
	}
}

func (p *TSStreamProcessor) logMetrics(metrics ProcessingMetrics) {
	jsonMetrics, err := json.Marshal(metrics)
	if err != nil {
		rlog.Error(p.rmngCtx).Err(err).Msg("Error marshaling metrics")
		return
	}
	rlog.Info(p.rmngCtx).Msgf("METRICS: %s", jsonMetrics)
}

func (p *TSStreamProcessor) ProcessRecord(record events.DynamoDBEventRecord) error {
	startTime := time.Now()
	metrics := ProcessingMetrics{
		EventType: record.EventName,
	}
	defer func() {
		metrics.ProcessingTimeMs = time.Since(startTime).Milliseconds()
		p.logMetrics(metrics)
	}()

	// Note: Event filtering is now handled at the infrastructure level in stack.py
	// Only INSERT events will reach this function due to the DynamoDB stream event filter

	// Extract the new image (current state)
	newImage := record.Change.NewImage
	if newImage == nil {
		return nil
	}

	// Convert DynamoDB attribute values to a timeseries entry
	conversionStart := time.Now()
	rawEntry, err := p.timeseriesDB.UnMarshalToTimeseriesEntry(newImage)
	if err != nil {
		p.logSkippedRecord(record, rmerror.NewRMError(err, "failed to convert DynamoDB record to timeseries entry"))
		return nil
	}
	metrics.ConversionTimeMs = time.Since(conversionStart).Milliseconds()

	// Process all window aggregations using the processor
	aggregationStart := time.Now()
	if err := p.processor.ProcessTimeseriesEntry(rawEntry); err != nil {
		if errors.Is(err, timeseries.ErrUnaggregatableValue) {
			p.logSkippedRecord(record, err)
			return nil
		}
		return rmerror.NewRMError(err, "failed to process window aggregations")
	}
	metrics.AggregationTimeMs = time.Since(aggregationStart).Milliseconds()

	return nil
}

// logSkippedRecord records a sample that retrying can never aggregate; the raw table still holds it.
func (p *TSStreamProcessor) logSkippedRecord(record events.DynamoDBEventRecord, err error) {
	nodeKeyDt, ts := seriesAndTimestamp(record)
	rlog.Warn(p.rmngCtx).Err(err).Str("node_key_dt", nodeKeyDt).Int64("ts", ts).Str("event_id", record.EventID).Msg("Skipping timeseries record that cannot be aggregated")
}

// ProcessRecords folds a batch in and returns the records Lambda must redeliver. A failure also holds back the rest of its series in this batch: folding a later sample would mark the failed one stale on redelivery.
func (p *TSStreamProcessor) ProcessRecords(records []events.DynamoDBEventRecord) events.DynamoDBEventResponse {
	batchStartTime := time.Now()
	metrics := ProcessingMetrics{
		BatchSize: len(records),
	}
	var failures []events.DynamoDBBatchItemFailure
	defer func() {
		metrics.BatchTimeMs = time.Since(batchStartTime).Milliseconds()
		metrics.FailedRecords = len(failures)
		p.logMetrics(metrics)
	}()

	failedSeries := make(map[string]bool)
	for _, record := range sortBySeriesAndTimestamp(records) {
		nodeKeyDt, ts := seriesAndTimestamp(record)
		if !failedSeries[nodeKeyDt] {
			err := p.ProcessRecord(record)
			if err == nil {
				continue
			}
			rlog.Error(p.rmngCtx).Err(err).Str("node_key_dt", nodeKeyDt).Int64("ts", ts).Str("sequence_number", record.Change.SequenceNumber).Msg("Failed to process timeseries record; reporting it for redelivery")
			failedSeries[nodeKeyDt] = true
		}
		failures = append(failures, events.DynamoDBBatchItemFailure{ItemIdentifier: record.Change.SequenceNumber})
	}
	return events.DynamoDBEventResponse{BatchItemFailures: failures}
}

// sortBySeriesAndTimestamp returns a copy of the batch ordered by node_key_dt, then ts, so each parameter's samples are folded in chronologically: [a@3, b@1, a@1] -> [a@1, a@3, b@1]. A record without a readable node_key_dt or ts sorts first and ProcessRecord handles it as before.
func sortBySeriesAndTimestamp(records []events.DynamoDBEventRecord) []events.DynamoDBEventRecord {
	sorted := slices.Clone(records)
	slices.SortStableFunc(sorted, func(a, b events.DynamoDBEventRecord) int {
		aKey, aTs := seriesAndTimestamp(a)
		bKey, bTs := seriesAndTimestamp(b)
		return cmp.Or(cmp.Compare(aKey, bKey), cmp.Compare(aTs, bTs))
	})
	return sorted
}

func seriesAndTimestamp(record events.DynamoDBEventRecord) (string, int64) {
	image := record.Change.NewImage
	var key string
	if attr, ok := image["node_key_dt"]; ok && attr.DataType() == events.DataTypeString {
		key = attr.String()
	}
	var ts int64
	if attr, ok := image["ts"]; ok && attr.DataType() == events.DataTypeNumber {
		ts, _ = strconv.ParseInt(attr.Number(), 10, 64)
	}
	return key, ts
}

// HandleRequest returns a partial-batch response, which the event-source mapping honours because it enables report_batch_item_failures.
func HandleRequest(ctx context.Context, event events.DynamoDBEvent) (events.DynamoDBEventResponse, error) {
	return NewTSStreamProcessor().ProcessRecords(event.Records), nil
}

func main() {
	lambda.Start(HandleRequest)
}
