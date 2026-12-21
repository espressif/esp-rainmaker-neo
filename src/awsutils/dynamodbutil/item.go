// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package dynamodbutil

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/expression"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Get reads one item; found is false when no item has key. With Project, an item holding none of the projected attributes also reads as not found, as DynamoDB returns it empty.
func (t *Table[T]) Get(ctx context.Context, key Key, opts ...ReadOpts) (item T, found bool, err error) {
	o := single("Get", opts)
	in := &dynamodb.GetItemInput{TableName: aws.String(t.schema.Name), Key: key}
	if o.Consistent {
		in.ConsistentRead = aws.Bool(true)
	}
	expr, err := exprParts{project: o.Project}.build()
	if err != nil {
		return item, false, t.wrap("get", err)
	}
	in.ProjectionExpression = expr.Projection()
	in.ExpressionAttributeNames = expr.Names()
	out, err := t.client.GetItem(ctx, in)
	if err != nil {
		return item, false, t.wrap("get", err)
	}
	if len(out.Item) == 0 {
		return item, false, nil
	}
	if err := attributevalue.UnmarshalMap(out.Item, &item); err != nil {
		return item, false, t.wrap("get", err)
	}
	return item, true, nil
}

// Create writes item only if no item with its key exists.
func (t *Table[T]) Create(ctx context.Context, item T, opts ...WriteOpts) error {
	o := single("Create", opts)
	if err := o.rejectLock("create"); err != nil {
		return t.wrap("create", err)
	}
	return t.put(ctx, "create", item, t.createCondition(o.If), o)
}

// Put writes item whole, replacing any existing item; only an If condition guards it.
func (t *Table[T]) Put(ctx context.Context, item T, opts ...WriteOpts) error {
	o := single("Put", opts)
	if err := o.rejectLock("put"); err != nil {
		return t.wrap("put", err)
	}
	return t.put(ctx, "put", item, o.If, o)
}

func (t *Table[T]) put(ctx context.Context, op string, item T, cond expression.ConditionBuilder, o WriteOpts) error {
	av, err := marshalItemWithoutNulls(item)
	if err != nil {
		return t.wrap(op, err)
	}
	expr, err := exprParts{cond: cond}.build()
	if err != nil {
		return t.wrap(op, err)
	}
	in := &dynamodb.PutItemInput{
		TableName:                 aws.String(t.schema.Name),
		Item:                      av,
		ConditionExpression:       expr.Condition(),
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
	}
	if o.ReturnOld {
		in.ReturnValues = types.ReturnValueAllOld
		in.ReturnValuesOnConditionCheckFailure = types.ReturnValuesOnConditionCheckFailureAllOld
	}
	_, err = t.client.PutItem(ctx, in)
	return t.wrap(op, err)
}

// Update applies update to an existing item and returns the item as it is afterwards, or as it was before with ReturnOld. A missing item fails the condition.
func (t *Table[T]) Update(ctx context.Context, key Key, update expression.UpdateBuilder, opts ...WriteOpts) (T, error) {
	o := single("Update", opts)
	lock, err := o.Lock.condition()
	if err != nil {
		return *new(T), t.wrap("update", err)
	}
	return t.update(ctx, "update", key, update, t.existingCondition(and(lock, o.If)), o)
}

// Upsert is Update that creates the item when it is missing.
func (t *Table[T]) Upsert(ctx context.Context, key Key, update expression.UpdateBuilder, opts ...WriteOpts) (T, error) {
	o := single("Upsert", opts)
	if err := o.rejectLock("upsert"); err != nil {
		return *new(T), t.wrap("upsert", err)
	}
	return t.update(ctx, "upsert", key, update, o.If, o)
}

func (t *Table[T]) update(ctx context.Context, op string, key Key, update expression.UpdateBuilder, cond expression.ConditionBuilder, o WriteOpts) (T, error) {
	var item T
	expr, err := exprParts{cond: cond, update: &update}.build()
	if err != nil {
		return item, t.wrap(op, err)
	}
	in := &dynamodb.UpdateItemInput{
		TableName:                 aws.String(t.schema.Name),
		Key:                       key,
		UpdateExpression:          expr.Update(),
		ConditionExpression:       expr.Condition(),
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
		ReturnValues:              types.ReturnValueAllNew,
	}
	if o.ReturnOld {
		in.ReturnValues = types.ReturnValueAllOld
		in.ReturnValuesOnConditionCheckFailure = types.ReturnValuesOnConditionCheckFailureAllOld
	}
	out, err := t.client.UpdateItem(ctx, in)
	if err != nil {
		return item, t.wrap(op, err)
	}
	if err := attributevalue.UnmarshalMap(out.Attributes, &item); err != nil {
		return item, t.wrap(op, err)
	}
	return item, nil
}

// UpdateFrom SETs every non-key attribute item marshals to, leaving attributes it omits untouched: {id:"a", name:"x"} with omitempty on an empty age updates name only. An attribute that marshals to NULL, such as an emptied set, is removed.
func (t *Table[T]) UpdateFrom(ctx context.Context, item T, opts ...WriteOpts) (T, error) {
	var zero T
	av, err := attributevalue.MarshalMap(item)
	if err != nil {
		return zero, t.wrap("update", err)
	}
	keyNames := t.baseKeyNames()
	key, err := pickKey(av, keyNames)
	if err != nil {
		return zero, t.wrap("update", err)
	}
	var update expression.UpdateBuilder
	fields := 0
	// Sorted so the generated expression, and so any test asserting on it, is stable.
	for _, name := range slices.Sorted(maps.Keys(av)) {
		if slices.Contains(keyNames, name) {
			continue
		}
		if isNullAttribute(av[name]) {
			update = update.Remove(expression.Name(name))
		} else {
			update = update.Set(expression.Name(name), expression.Value(av[name]))
		}
		fields++
	}
	if fields == 0 {
		return zero, t.wrap("update", errors.New("item has no attributes besides its key"))
	}
	return t.Update(ctx, key, update, single("UpdateFrom", opts))
}

// Delete removes an existing item. A missing item fails the condition.
func (t *Table[T]) Delete(ctx context.Context, key Key, opts ...WriteOpts) error {
	o := single("Delete", opts)
	if err := o.rejectLock("delete"); err != nil {
		return t.wrap("delete", err)
	}
	return t.delete(ctx, "delete", key, t.existingCondition(o.If), o)
}

// DeleteAllowMissing is Delete that succeeds when the item is already gone.
func (t *Table[T]) DeleteAllowMissing(ctx context.Context, key Key, opts ...WriteOpts) error {
	o := single("DeleteAllowMissing", opts)
	if err := o.rejectLock("delete allow missing"); err != nil {
		return t.wrap("delete allow missing", err)
	}
	return t.delete(ctx, "delete allow missing", key, o.If, o)
}

func (t *Table[T]) delete(ctx context.Context, op string, key Key, cond expression.ConditionBuilder, o WriteOpts) error {
	expr, err := exprParts{cond: cond}.build()
	if err != nil {
		return t.wrap(op, err)
	}
	in := &dynamodb.DeleteItemInput{
		TableName:                 aws.String(t.schema.Name),
		Key:                       key,
		ConditionExpression:       expr.Condition(),
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
	}
	if o.ReturnOld {
		in.ReturnValues = types.ReturnValueAllOld
		in.ReturnValuesOnConditionCheckFailure = types.ReturnValuesOnConditionCheckFailureAllOld
	}
	_, err = t.client.DeleteItem(ctx, in)
	return t.wrap(op, err)
}

// StringAttr is an S attribute's value, "" when it is absent or not a string.
func StringAttr(item map[string]types.AttributeValue, name string) string {
	if stringValue, ok := item[name].(*types.AttributeValueMemberS); ok {
		return stringValue.Value
	}
	return ""
}

// StringListAttr is the strings of an L or SS attribute, in stored order, nil when it is absent; an L entry that is not a string is skipped.
func StringListAttr(item map[string]types.AttributeValue, name string) []string {
	switch attr := item[name].(type) {
	case *types.AttributeValueMemberSS:
		return append([]string(nil), attr.Value...)
	case *types.AttributeValueMemberL:
		var out []string
		for _, entry := range attr.Value {
			if stringValue, ok := entry.(*types.AttributeValueMemberS); ok {
				out = append(out, stringValue.Value)
			}
		}
		return out
	}
	return nil
}

// marshalItemWithoutNulls drops NULL attributes because the SDK marshals an empty set as NULL even with omitempty, and a stored NULL makes a later ADD to that set fail.
func marshalItemWithoutNulls(item any) (map[string]types.AttributeValue, error) {
	av, err := attributevalue.MarshalMap(item)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(av, func(_ string, v types.AttributeValue) bool { return isNullAttribute(v) })
	return av, nil
}

func isNullAttribute(v types.AttributeValue) bool {
	_, ok := v.(*types.AttributeValueMemberNULL)
	return ok
}
