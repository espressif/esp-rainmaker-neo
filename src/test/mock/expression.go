// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mock

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// We simply need to define ways to 'evaluate' the expression for a given AttributeValue
type Mexpression struct {
	// This could be a KeyCondition, Filter, UpdateExpr or a Projection :-/ maybe we need to split this up
	Expr   *string
	Names  map[string]string
	Values map[string]types.AttributeValue

	ast      condNode
	astErr   error
	astBuilt bool

	// Item is the item as it was before the update, which an update's operands read: "SET a = a + :one".
	Item map[string]types.AttributeValue
}

// NewMexpression creates a new mock expression
func NewMexpression(Expr *string,
	Names map[string]string,
	Values map[string]types.AttributeValue) *Mexpression {
	return &Mexpression{Expr: Expr, Names: Names, Values: Values}
}

// getName returns the name of the given expression name from AttributeNames
func (e *Mexpression) getName(n string) string {
	if strings.HasPrefix(n, "#") {
		return e.Names[n]
	} else {
		return n
	}
}

// PathSep joins the segments of a document path resolvePath returns. A placeholder's own name may hold a '.', so a dot cannot separate them.
const PathSep = "\x00"

// resolvePath turns an update's target into the document path it names: "#0.#1" -> "sidewalk" + PathSep + "lock_owner". A single name comes back unchanged, so a top-level attribute is still item[name].
func (e *Mexpression) resolvePath(raw string) string {
	if strings.Contains(raw, "[") {
		return e.getName(raw)
	}
	parts := strings.Split(raw, ".")
	for i, part := range parts {
		parts[i] = e.getName(part)
	}
	return strings.Join(parts, PathSep)
}

// errInvalidDocumentPath is what DynamoDB answers when an update names a nested attribute whose parent map does not exist.
var errInvalidDocumentPath = errors.New("ValidationException: The document path provided in the update expression is invalid for update")

// GetAt reads the attribute at a path resolvePath returned, or nil when any segment is absent.
func GetAt(item map[string]types.AttributeValue, path string) types.AttributeValue {
	segs := strings.Split(path, PathSep)
	var cur types.AttributeValue = &types.AttributeValueMemberM{Value: item}
	for _, seg := range segs {
		doc, ok := cur.(*types.AttributeValueMemberM)
		if !ok {
			return nil
		}
		if cur = doc.Value[seg]; cur == nil {
			return nil
		}
	}
	return cur
}

// parentMap is the map holding the last segment of path, or an error when a parent is absent or not a map.
func parentMap(item map[string]types.AttributeValue, path string) (map[string]types.AttributeValue, string, error) {
	segs := strings.Split(path, PathSep)
	doc := item
	for _, seg := range segs[:len(segs)-1] {
		next, ok := doc[seg].(*types.AttributeValueMemberM)
		if !ok {
			return nil, "", errInvalidDocumentPath
		}
		doc = next.Value
	}
	return doc, segs[len(segs)-1], nil
}

// SetAt writes value at path. Every parent must already be a map, as the service requires.
func SetAt(item map[string]types.AttributeValue, path string, value types.AttributeValue) error {
	doc, leaf, err := parentMap(item, path)
	if err != nil {
		return err
	}
	doc[leaf] = value
	return nil
}

// DeleteAt removes the attribute at path; an absent attribute is nothing to remove, an absent parent an error.
func DeleteAt(item map[string]types.AttributeValue, path string) error {
	doc, leaf, err := parentMap(item, path)
	if err != nil {
		return err
	}
	delete(doc, leaf)
	return nil
}

// operandValue is one side of an update's value: a :value, a path, or if_not_exists(path, :value), read against e.Item.
func (e *Mexpression) operandValue(operand string) (types.AttributeValue, error) {
	operand = strings.TrimSpace(operand)
	if strings.HasPrefix(operand, ":") {
		return e.getValue(operand)
	}
	if match := ifNotExistsRegex.FindStringSubmatch(operand); match != nil {
		if current := GetAt(e.Item, e.resolvePath(strings.TrimSpace(match[1]))); current != nil {
			return current, nil
		}
		return e.getValue(strings.TrimSpace(match[2]))
	}
	current := GetAt(e.Item, e.resolvePath(operand))
	if current == nil {
		return nil, fmt.Errorf("ValidationException: The provided expression refers to an attribute that does not exist in the item: %s", operand)
	}
	return current, nil
}

// arithmetic evaluates "a + b" or "a - b" over two numbers.
func (e *Mexpression) arithmetic(lhs, op, rhs string) (types.AttributeValue, error) {
	left, err := e.operandValue(lhs)
	if err != nil {
		return nil, err
	}
	right, err := e.operandValue(rhs)
	if err != nil {
		return nil, err
	}
	leftNumber, leftIsNumber := left.(*types.AttributeValueMemberN)
	rightNumber, rightIsNumber := right.(*types.AttributeValueMemberN)
	if !leftIsNumber || !rightIsNumber {
		return nil, errors.New("ValidationException: An operand in the update expression has an incorrect data type")
	}
	if leftInt, err := strconv.ParseInt(leftNumber.Value, 10, 64); err == nil {
		if rightInt, err := strconv.ParseInt(rightNumber.Value, 10, 64); err == nil {
			if op == "-" {
				rightInt = -rightInt
			}
			return &types.AttributeValueMemberN{Value: strconv.FormatInt(leftInt+rightInt, 10)}, nil
		}
	}
	leftFloat, err := strconv.ParseFloat(leftNumber.Value, 64)
	if err != nil {
		return nil, err
	}
	rightFloat, err := strconv.ParseFloat(rightNumber.Value, 64)
	if err != nil {
		return nil, err
	}
	if op == "-" {
		rightFloat = -rightFloat
	}
	return &types.AttributeValueMemberN{Value: strconv.FormatFloat(leftFloat+rightFloat, 'f', -1, 64)}, nil
}

// splitArithmetic splits "x + y" or "x - y" at its operator outside any parentheses: "if_not_exists(#0, :0) + :1" -> ("if_not_exists(#0, :0)", "+", ":1").
func splitArithmetic(valueExpr string) (lhs, op, rhs string, ok bool) {
	depth := 0
	for i := 0; i < len(valueExpr); i++ {
		switch char := valueExpr[i]; {
		case char == '(':
			depth++
		case char == ')':
			depth--
		case depth == 0 && (char == '+' || char == '-') && i > 0 && valueExpr[i-1] == ' ':
			return strings.TrimSpace(valueExpr[:i]), string(char), strings.TrimSpace(valueExpr[i+1:]), true
		}
	}
	return "", "", "", false
}

// getValue returns the value of the given expression name from AttributeValues
func (e *Mexpression) getValue(n string) (types.AttributeValue, error) {
	if strings.HasPrefix(n, ":") {
		return e.Values[n], nil
	} else {
		return nil, errors.New("invalid value name")
	}
}

// CompareAttributeValues compares two DynamoDB attribute values
// Returns: -1 if val1 < val2, 0 if equal, 1 if val1 > val2
func CompareAttributeValues(val1, val2 types.AttributeValue) int {
	// Handle nil values
	if val1 == nil && val2 == nil {
		return 0
	}
	if val1 == nil {
		return -1
	}
	if val2 == nil {
		return 1
	}

	// Handle string values
	if s1, ok1 := val1.(*types.AttributeValueMemberS); ok1 {
		if s2, ok2 := val2.(*types.AttributeValueMemberS); ok2 {
			if s1.Value < s2.Value {
				return -1
			} else if s1.Value > s2.Value {
				return 1
			}
			return 0
		}
	}

	// Handle numeric values
	if n1, ok1 := val1.(*types.AttributeValueMemberN); ok1 {
		if n2, ok2 := val2.(*types.AttributeValueMemberN); ok2 {
			// Parse as int64 first, then float64 if that fails
			if i1, err1 := strconv.ParseInt(n1.Value, 10, 64); err1 == nil {
				if i2, err2 := strconv.ParseInt(n2.Value, 10, 64); err2 == nil {
					if i1 < i2 {
						return -1
					} else if i1 > i2 {
						return 1
					}
					return 0
				}
			}

			// Fall back to float comparison
			if f1, err1 := strconv.ParseFloat(n1.Value, 64); err1 == nil {
				if f2, err2 := strconv.ParseFloat(n2.Value, 64); err2 == nil {
					if f1 < f2 {
						return -1
					} else if f1 > f2 {
						return 1
					}
					return 0
				}
			}
		}
	}

	// Handle boolean values
	if b1, ok1 := val1.(*types.AttributeValueMemberBOOL); ok1 {
		if b2, ok2 := val2.(*types.AttributeValueMemberBOOL); ok2 {
			if !b1.Value && b2.Value {
				return -1
			} else if b1.Value && !b2.Value {
				return 1
			}
			return 0
		}
	}

	// Default: treat as strings
	return strings.Compare(fmt.Sprintf("%v", val1), fmt.Sprintf("%v", val2))
}

// condition parses the expression once and caches it, so a Query that evaluates the same condition against every row pays for the parse only once.
func (e *Mexpression) condition() (condNode, error) {
	if !e.astBuilt {
		e.ast, e.astErr = parseCondition(*e.Expr)
		e.astBuilt = true
	}
	return e.ast, e.astErr
}

// Evaluate reports whether the item satisfies the condition. An expression the parser cannot handle is an error, never a silent true: a predicate that matches every row turns a filtered read into an unfiltered one that still looks successful.
func (e *Mexpression) Evaluate(av map[string]types.AttributeValue) (bool, error) {
	if e.Expr == nil || strings.TrimSpace(*e.Expr) == "" {
		return true, nil
	}
	node, err := e.condition()
	if err != nil {
		return false, fmt.Errorf("ValidationException: %w in expression %q", err, *e.Expr)
	}
	ok, err := node.eval(e, av)
	if err != nil {
		return false, fmt.Errorf("ValidationException: %w in expression %q", err, *e.Expr)
	}
	return ok, nil
}

// attrContains mirrors DynamoDB's contains() function: substring containment
// for a String attribute, or set membership for a String/Number set. Returns
// false for a missing attribute or a type mismatch between container and
// operand, matching DynamoDB's behaviour of simply not matching.
func attrContains(container types.AttributeValue, operand types.AttributeValue) bool {
	switch c := container.(type) {
	case *types.AttributeValueMemberS:
		if op, ok := operand.(*types.AttributeValueMemberS); ok {
			return strings.Contains(c.Value, op.Value)
		}
	case *types.AttributeValueMemberSS:
		if op, ok := operand.(*types.AttributeValueMemberS); ok {
			for _, v := range c.Value {
				if v == op.Value {
					return true
				}
			}
		}
	case *types.AttributeValueMemberNS:
		if op, ok := operand.(*types.AttributeValueMemberN); ok {
			for _, v := range c.Value {
				if v == op.Value {
					return true
				}
			}
		}
	}
	return false
}

// GetNamesList returns the list of names in the expression, if the expression is a NamesList
func (e *Mexpression) GetNamesList() []string {
	if e.Expr == nil {
		return []string{}
	}

	var output []string
	names := strings.Split(*e.Expr, ", ")
	for _, name := range names {
		n := e.getName(name)
		output = append(output, n)
	}
	return output
}

type UpdateOp int

const (
	Set UpdateOp = iota + 1
	SetDone
	Delete
	Add
	ListAppend
	ListRemove
	// SetIfNotExists is SET a = if_not_exists(a, v): v only when a is absent.
	SetIfNotExists
)

var ifNotExistsRegex = regexp.MustCompile(`^if_not_exists\s*\(\s*([^,\s]+)\s*,\s*([^)\s]+)\s*\)$`)

// ProcessUpdate processes the update expression, if the expression is an UpdateExpr
// The function f is called for each update operation, with the operation type, the name of the attribute and the value
// In the case of 'Set', the function is repeatedly called for every attribute being set, and a 'SetDone' is called to indicate that all 'Set' operations are done
/*
syntax:

update-expression ::=
       [ SET action [, action] ... ]
       [ REMOVE action [, action] ...]
       [ ADD action [, action] ... ]
       [ DELETE action [, action] ...]
*/
func (e *Mexpression) ProcessUpdate(f func(UpdateOp, string, types.AttributeValue)) error {
	if e.Expr == nil {
		return nil
	}
	lines := strings.Split(*e.Expr, "\n")

	for _, line := range lines {
		terms := strings.SplitN(line, " ", 2)
		if len(terms) == 2 {
			action := terms[0]
			chunk := terms[1]
			switch action {
			case "SET":
				// Split by comma but preserve list_append(..., ...) structure
				assignments := splitPreservingParentheses(chunk, ',')
				for _, assignment := range assignments {
					assignment = strings.TrimSpace(assignment)

					if strings.Contains(assignment, "list_append") {
						// Handle list_append: SET a = list_append(a, b) or SET a = list_append(if_not_exists(a, default), b)
						listAppendRegex := regexp.MustCompile(`(\S+)\s*=\s*list_append\s*\((.*)\)`)
						if matches := listAppendRegex.FindStringSubmatch(assignment); matches != nil {
							targetList := strings.TrimSpace(matches[1])
							argsStr := matches[2]

							// Parse the arguments, handling nested parentheses
							args := splitPreservingParentheses(argsStr, ',')
							if len(args) >= 2 {
								// The second argument is what we append
								appendValue := strings.TrimSpace(args[1])
								value, err := e.getValue(appendValue)
								if err != nil {
									return err
								}
								f(ListAppend, e.getName(targetList), value)
							}
						}
					} else {
						// Handle regular assignment: SET a = b
						parts := strings.Split(assignment, "=")
						if len(parts) == 2 {
							name := strings.TrimSpace(parts[0])
							valueExpr := strings.TrimSpace(parts[1])
							if m := ifNotExistsRegex.FindStringSubmatch(valueExpr); m != nil {
								if strings.TrimSpace(m[1]) != name {
									return errors.New("if_not_exists on another attribute is not supported")
								}
								value, err := e.getValue(strings.TrimSpace(m[2]))
								if err != nil {
									return err
								}
								f(SetIfNotExists, e.resolvePath(name), value)
								continue
							}
							if lhs, op, rhs, ok := splitArithmetic(valueExpr); ok {
								value, err := e.arithmetic(lhs, op, rhs)
								if err != nil {
									return err
								}
								f(Set, e.resolvePath(name), value)
								continue
							}
							value, err := e.getValue(valueExpr)
							if err != nil {
								return err
							}
							f(Set, e.resolvePath(name), value)
						}
					}
				}
				f(SetDone, "", nil)
			case "REMOVE":
				terms := strings.Split(chunk, ", ")
				for _, term := range terms {
					items := strings.Fields(term)
					if len(items) == 1 {
						// Check if this is a list index removal
						if strings.Contains(items[0], "[") {
							listMatch := regexp.MustCompile(`([^[]+)\[(\d+)\]`)
							if matches := listMatch.FindStringSubmatch(items[0]); matches != nil {
								listName := matches[1]
								indexStr := matches[2]
								index, _ := strconv.Atoi(indexStr)
								// Pass the index as a Number AttributeValue
								f(ListRemove, e.getName(listName), &types.AttributeValueMemberN{Value: strconv.Itoa(index)})
							}
						} else {
							f(Delete, e.resolvePath(items[0]), nil)
						}
					}
				}
				f(SetDone, "", nil)
			case "ADD":
				terms := strings.Split(chunk, ", ")
				for _, term := range terms {
					items := strings.Fields(term)
					if len(items) == 2 {
						if value, err := e.getValue(items[1]); err == nil {
							f(Add, e.getName(items[0]), value)
						} else {
							return err
						}
					}
				}
				f(SetDone, "", nil)
			}
		}
	}
	return nil
}

// Helper function to split string by separator while preserving parentheses content
func splitPreservingParentheses(s string, sep rune) []string {
	var result []string
	var current strings.Builder
	parenCount := 0

	for _, ch := range s {
		switch {
		case ch == '(':
			parenCount++
			current.WriteRune(ch)
		case ch == ')':
			parenCount--
			current.WriteRune(ch)
		case ch == sep && parenCount == 0:
			// Only split when we're not inside parentheses
			if current.Len() > 0 {
				result = append(result, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(ch)
		}
	}

	// Add the last part if there is one
	if current.Len() > 0 {
		result = append(result, current.String())
	}

	return result
}
