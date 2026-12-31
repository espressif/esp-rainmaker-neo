// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

type (
	Trigger       = nodeTrigger
	Operator      = operator
	TriggerResult = triggerResult
)

const (
	OpEq = opEq
	OpNe = opNe
	OpGt = opGt
	OpLt = opLt
	OpGe = opGe
	OpLe = opLe
)

var EvaluateTriggers = evaluateTriggers
