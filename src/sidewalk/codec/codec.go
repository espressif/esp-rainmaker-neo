// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package codec is the wire format for parameters sent over Amazon Sidewalk, both ways: the firmware team's RainMaker CBOR Codec v1.
//
// A message is one CBOR map, {id: value, ...}, where the id is the code the node's config gives the parameter (BuildKeyTable) and the value a bool, an integer, a half-precision float or an enum's index into its valid_strs: {1: true} -> A1 01 F5. A multi-frame message, the only kind with a header, and a free-form string are not supported.
//
// A from-node message is partly applied: an id the key table does not know is skipped with its value. Anything else out of the format fails the whole frame.
package codec

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

// version is the codec version this build reads and writes.
const version uint8 = 1

const (
	cborUint      = 0 << 5
	cborNegInt    = 1 << 5
	cborText      = 3 << 5
	cborMap       = 5 << 5
	cborFalse     = 0xF4
	cborTrue      = 0xF5
	cborNull      = 0xF6
	cborUndefined = 0xF7
	cborHalf      = 0xF9
	cborSingle    = 0xFA
	cborDouble    = 0xFB

	// maxHalf is the largest finite half-precision value.
	maxHalf = 65504

	// seqKey is the spec's reserved key for an optional sequence number, accepted and ignored: from-node messages are not ordered, and the from-node function writes sent_at beside the params.
	seqKey = -1
)

var (
	ErrShortFrame      = errors.New("codec: frame ended early")
	ErrUnknownKey      = errors.New("codec: no parameter has this id")
	ErrUnsupportedType = errors.New("codec: parameter type cannot be carried")
	ErrDuplicateParam  = errors.New("codec: configuration declares a parameter twice")
	ErrReservedName    = errors.New("codec: configuration declares the reserved id notify")
	ErrInvalidID       = errors.New("codec: parameter id is not an integer from 0 to 255")
	ErrDuplicateID     = errors.New("codec: two parameters share an id")
	ErrInvalidStrs     = errors.New("codec: valid_strs is not a list of strings")
	ErrUnknownVersion  = errors.New("codec: frame carries a version this build does not know")
	ErrMultiFrame      = errors.New("codec: multi-frame messages are not supported")
	ErrTrailingBytes   = errors.New("codec: frame carries bytes after its map")
	ErrValueOutOfRange = errors.New("codec: value does not fit the parameter's encoding")
	ErrMalformed       = errors.New("codec: not the CBOR subset this format allows")
	ErrTypeMismatch    = errors.New("codec: value type does not match the parameter")
	ErrDuplicateKey    = errors.New("codec: parameter appears twice in one frame")
)

// ValueType is how a parameter's value travels.
type ValueType uint8

const (
	// TypeNone never travels: a free-form string, an array or an object.
	TypeNone ValueType = iota
	TypeBool
	TypeInt
	// TypeFloat travels as a half-precision float in both directions.
	TypeFloat
	// TypeEnum is a string with valid_strs, travelling as its index in that list.
	TypeEnum
)

// ValueTypeFor maps a scalar data type onto how it travels. A string travels only as an enum, which takes its valid_strs too (see BuildKeyTable).
func ValueTypeFor(dataType string) (ValueType, error) {
	switch NormalizeDataType(dataType) {
	case config.DataTypeBool:
		return TypeBool, nil
	case config.DataTypeInt:
		return TypeInt, nil
	case config.DataTypeFloat:
		return TypeFloat, nil
	default:
		return TypeNone, rmerror.NewRMError(ErrUnsupportedType, fmt.Sprintf("%q", dataType))
	}
}

// NormalizeDataType lowers a data type to the spelling config.DataType* uses: "BOOL" -> "bool". The fold is ASCII-only, as firmware compares, so "İNT" does not become "int".
func NormalizeDataType(dataType string) string {
	lowered := []byte(dataType)
	for i, char := range lowered {
		if 'A' <= char && char <= 'Z' {
			lowered[i] = char + ('a' - 'A')
		}
	}
	return string(lowered)
}

// Entry is one parameter in a frame, resolved against the node's dictionary.
type Entry struct {
	ID     uint8
	Device string
	Param  string
	Type   ValueType
	// Strs is an enum's valid_strs, nil for any other type.
	Strs []string
	// Value is a bool, an int32, a float64 or, for an enum, a string, according to Type.
	Value interface{}
}

// EncodeFrame writes a single-frame message. Entries come from KeyTable.Lookup, which is what supplies each ID.
func EncodeFrame(entries []Entry) ([]byte, error) {
	sorted := append([]Entry(nil), entries...)
	// Ascending ids give the RFC 8949 deterministic key order, so the same write always produces the same bytes.
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	out := appendHead(nil, cborMap, uint64(len(sorted)))
	for i, entry := range sorted {
		if i > 0 && sorted[i-1].ID == entry.ID {
			return nil, rmerror.NewRMError(ErrDuplicateKey, fmt.Sprintf("%s.%s", entry.Device, entry.Param))
		}
		out = appendHead(out, cborUint, uint64(entry.ID))

		var err error
		if out, err = appendValue(out, entry); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func appendValue(out []byte, entry Entry) ([]byte, error) {
	switch entry.Type {
	case TypeBool:
		value, ok := entry.Value.(bool)
		if !ok {
			return nil, rmerror.NewRMError(ErrTypeMismatch, fmt.Sprintf("%s.%s is bool", entry.Device, entry.Param))
		}
		if value {
			return append(out, cborTrue), nil
		}
		return append(out, cborFalse), nil
	case TypeInt:
		value, ok, exact := toInt32(entry.Value)
		if !ok {
			return nil, rmerror.NewRMError(ErrTypeMismatch, fmt.Sprintf("%s.%s is int", entry.Device, entry.Param))
		}
		if !exact {
			return nil, rmerror.NewRMError(ErrValueOutOfRange, fmt.Sprintf("%s.%s", entry.Device, entry.Param))
		}
		if value < 0 {
			return appendHead(out, cborNegInt, uint64(-1-int64(value))), nil
		}
		return appendHead(out, cborUint, uint64(value)), nil
	case TypeFloat:
		value, ok := toFloat64(entry.Value)
		if !ok {
			return nil, rmerror.NewRMError(ErrTypeMismatch, fmt.Sprintf("%s.%s is float", entry.Device, entry.Param))
		}
		half, err := halfBits(value)
		if err != nil {
			return nil, rmerror.NewRMError(err, fmt.Sprintf("%s.%s", entry.Device, entry.Param))
		}
		return append(out, cborHalf, byte(half>>8), byte(half)), nil //nolint:gosec // G115: splits the half into its two bytes
	case TypeEnum:
		value, ok := entry.Value.(string)
		if !ok {
			return nil, rmerror.NewRMError(ErrTypeMismatch, fmt.Sprintf("%s.%s is an enum", entry.Device, entry.Param))
		}
		// An exact match; the first wins should the list repeat a string.
		i := slices.Index(entry.Strs, value)
		if i < 0 {
			return nil, rmerror.NewRMError(ErrValueOutOfRange, fmt.Sprintf("%s.%s", entry.Device, entry.Param))
		}
		return appendHead(out, cborUint, uint64(i)), nil
	}
	return nil, rmerror.NewRMError(ErrUnsupportedType, fmt.Sprintf("%s.%s", entry.Device, entry.Param))
}

// appendHead writes a CBOR initial byte and argument in shortest form.
func appendHead(out []byte, major byte, argument uint64) []byte {
	switch {
	case argument < 24:
		return append(out, major|byte(argument))
	case argument <= math.MaxUint8:
		return append(out, major|24, byte(argument))
	case argument <= math.MaxUint16:
		return append(out, major|25, byte(argument>>8), byte(argument)) //nolint:gosec // G115: big-endian byte split of an argument at most 16 bits
	default:
		return append(out, major|26, byte(argument>>24), byte(argument>>16), byte(argument>>8), byte(argument)) //nolint:gosec // G115: big-endian byte split; arguments here are at most 32 bits
	}
}

// Decoded is a frame read back by DecodeFromNode.
type Decoded struct {
	// Entries are the parameters the key table knows, in frame order.
	Entries []Entry
	// Skipped are the ids the key table does not know, in frame order. Their values were read and discarded.
	Skipped []uint8
}

// DecodeFromNode reads a device's single-frame from-node message, skipping each id the key table does not know with its value: {2: true, 99: true} with 99 unknown -> id 2, and 99 skipped. A skipped value must be an integer, a definite-length text string, false, true, null, undefined or a float.
//
// The frame still fails whole when it is malformed, repeats a key, or gives a known id a value of the wrong type; and with ErrUnknownKey when every id in it is unknown.
func DecodeFromNode(frame []byte, keys KeyTable) (Decoded, error) {
	if len(frame) == 0 {
		return Decoded{}, ErrShortFrame
	}
	// A single frame starts with its map head. Anything else is a frame header, which only a multi-frame message carries: its version nibble is at most 9, so it can never be mistaken for a map head.
	if frame[0]&0xE0 != cborMap {
		if frameVersion := frame[0] >> 4; frameVersion != version {
			return Decoded{}, rmerror.NewRMError(ErrUnknownVersion, fmt.Sprintf("%d", frameVersion))
		}
		return Decoded{}, rmerror.NewRMError(ErrMultiFrame, fmt.Sprintf("header %#02x", frame[0]))
	}

	r := reader{buf: frame}
	_, count, err := r.head()
	if err != nil {
		return Decoded{}, err
	}
	// Every pair takes at least two bytes, so a larger count is a lie -- and trusting it would size the allocation below from radio input.
	if count > uint64(len(frame)-r.pos)/2 { //nolint:gosec // G115: r.pos never passes len(frame), so this is not negative
		return Decoded{}, ErrShortFrame
	}

	entries := make([]Entry, 0, count)
	var skipped []uint8
	seen := map[uint8]bool{}
	sawSeq := false
	for i := uint64(0); i < count; i++ {
		key, err := r.int()
		if err != nil {
			return Decoded{}, err
		}
		if key == seqKey && !sawSeq {
			sawSeq = true
			if major, _, err := r.head(); err != nil || major != cborUint {
				return Decoded{}, rmerror.NewRMError(ErrMalformed, "sequence number is not unsigned")
			}
			continue
		}
		if key < 0 || key > math.MaxUint8 {
			return Decoded{}, rmerror.NewRMError(ErrMalformed, fmt.Sprintf("key %d", key))
		}

		id := uint8(key)
		if seen[id] {
			return Decoded{}, rmerror.NewRMError(ErrDuplicateKey, fmt.Sprintf("id %#02x", id))
		}
		seen[id] = true

		known, ok := keys.byID[id]
		if !ok {
			if err := r.skip(); err != nil {
				return Decoded{}, rmerror.NewRMError(err, fmt.Sprintf("id %#02x: %v", id, err))
			}
			skipped = append(skipped, id)
			continue
		}
		value, err := r.value(known)
		if err != nil {
			return Decoded{}, rmerror.NewRMError(err, fmt.Sprintf("%s.%s: %v", known.Device, known.Param, err))
		}
		known.Value = value
		entries = append(entries, known)
	}

	if r.pos != len(frame) {
		return Decoded{}, rmerror.NewRMError(ErrTrailingBytes, fmt.Sprintf("%d bytes", len(frame)-r.pos))
	}
	if len(entries) == 0 && len(skipped) > 0 {
		return Decoded{}, rmerror.NewRMError(ErrUnknownKey, fmt.Sprintf("every id, %v", skipped))
	}
	// The spec's map carries one or more parameters. An empty one, or one holding only the sequence key, would otherwise count as a written from-node message with nothing in it.
	if len(entries) == 0 {
		return Decoded{}, rmerror.NewRMError(ErrMalformed, "no parameters")
	}
	return Decoded{Entries: entries, Skipped: skipped}, nil
}

type reader struct {
	buf []byte
	pos int
}

// head reads one CBOR initial byte and its argument. Indefinite lengths and 64-bit arguments are outside the subset.
func (r *reader) head() (major byte, argument uint64, err error) {
	if r.pos >= len(r.buf) {
		return 0, 0, ErrShortFrame
	}
	initial := r.buf[r.pos]
	r.pos++
	major, info := initial&0xE0, initial&0x1F

	var width int
	switch {
	case info < 24:
		return major, uint64(info), nil
	case info == 24:
		width = 1
	case info == 25:
		width = 2
	case info == 26:
		width = 4
	default:
		return 0, 0, rmerror.NewRMError(ErrMalformed, fmt.Sprintf("initial byte %#02x", initial))
	}
	if r.pos+width > len(r.buf) {
		return 0, 0, ErrShortFrame
	}
	for _, octet := range r.buf[r.pos : r.pos+width] {
		argument = argument<<8 | uint64(octet)
	}
	r.pos += width
	// Shortest form only, so one value has exactly one encoding.
	if (width == 1 && argument < 24) || (width == 2 && argument <= math.MaxUint8) || (width == 4 && argument <= math.MaxUint16) {
		return 0, 0, rmerror.NewRMError(ErrMalformed, "integer not in shortest form")
	}
	return major, argument, nil
}

// int reads a CBOR integer of either sign.
func (r *reader) int() (int64, error) {
	major, argument, err := r.head()
	if err != nil {
		return 0, err
	}
	switch major {
	case cborUint:
		return int64(argument), nil //nolint:gosec // G115: head reads at most a 4-byte argument
	case cborNegInt:
		return -1 - int64(argument), nil //nolint:gosec // G115: head reads at most a 4-byte argument
	}
	return 0, rmerror.NewRMError(ErrMalformed, "key is not an integer")
}

func (r *reader) value(entry Entry) (interface{}, error) {
	if r.pos >= len(r.buf) {
		return nil, ErrShortFrame
	}
	switch entry.Type {
	case TypeBool:
		switch r.buf[r.pos] {
		case cborTrue:
			r.pos++
			return true, nil
		case cborFalse:
			r.pos++
			return false, nil
		}
		return nil, ErrTypeMismatch
	case TypeInt:
		if major := r.buf[r.pos] & 0xE0; major != cborUint && major != cborNegInt {
			return nil, ErrTypeMismatch
		}
		number, err := r.int()
		if err != nil {
			return nil, err
		}
		if number < math.MinInt32 || number > math.MaxInt32 {
			return nil, ErrValueOutOfRange
		}
		return int32(number), nil
	case TypeFloat:
		return r.float()
	case TypeEnum:
		// An index is unsigned, so a negative integer is the wrong type.
		if r.buf[r.pos]&0xE0 != cborUint {
			return nil, ErrTypeMismatch
		}
		_, index, err := r.head()
		if err != nil {
			return nil, err
		}
		if index >= uint64(len(entry.Strs)) {
			return nil, ErrValueOutOfRange
		}
		return entry.Strs[index], nil
	}
	return nil, ErrUnsupportedType
}

// skip reads past an unknown id's value: an integer, a definite-length text string, false, true, null, undefined or a float of any width, the float unchecked since it is discarded. Anything else is outside the subset.
func (r *reader) skip() error {
	if r.pos >= len(r.buf) {
		return ErrShortFrame
	}
	initial := r.buf[r.pos]
	switch initial {
	case cborFalse, cborTrue, cborNull, cborUndefined:
		r.pos++
		return nil
	}
	if width := floatWidth(initial); width > 0 {
		if r.pos+1+width > len(r.buf) {
			return ErrShortFrame
		}
		r.pos += 1 + width
		return nil
	}
	switch initial & 0xE0 {
	case cborUint, cborNegInt:
		_, _, err := r.head()
		return err
	case cborText:
		_, length, err := r.head()
		if err != nil {
			return err
		}
		if length > uint64(len(r.buf)-r.pos) { //nolint:gosec // G115: r.pos never passes len(r.buf), so this is not negative
			return ErrShortFrame
		}
		r.pos += int(length) //nolint:gosec // G115: n was checked to fit in what is left of the frame
		return nil
	}
	return rmerror.NewRMError(ErrMalformed, fmt.Sprintf("value %#02x", initial))
}

// floatWidth is how many bytes follow a float's initial byte, 0 when initial does not start a float.
func floatWidth(initial byte) int {
	switch initial {
	case cborHalf:
		return 2
	case cborSingle:
		return 4
	case cborDouble:
		return 8
	}
	return 0
}

// float reads a CBOR float of any width: the firmware sends half precision, and a wider one loses nothing. A value the shadow cannot hold as JSON fails the frame.
func (r *reader) float() (float64, error) {
	width := floatWidth(r.buf[r.pos])
	if width == 0 {
		return 0, ErrTypeMismatch
	}
	if r.pos+1+width > len(r.buf) {
		return 0, ErrShortFrame
	}
	var bits uint64
	for _, octet := range r.buf[r.pos+1 : r.pos+1+width] {
		bits = bits<<8 | uint64(octet)
	}
	r.pos += 1 + width

	var value float64
	switch width {
	case 2:
		value = halfValue(uint16(bits))
	case 4:
		value = float64(math.Float32frombits(uint32(bits)))
	default:
		value = math.Float64frombits(bits)
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, rmerror.NewRMError(ErrMalformed, "float is not finite")
	}
	return value, nil
}

// halfBits rounds value to the nearest half-precision value, ties to even.
func halfBits(value float64) (uint16, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value) > maxHalf {
		return 0, ErrValueOutOfRange
	}
	bits := math.Float64bits(value)
	sign := uint16(bits>>48) & 0x8000
	exp := int(bits>>52&0x7FF) - 1023 + 15
	mant := bits & (1<<52 - 1)

	var shift uint
	if exp > 0 {
		shift = 42
	} else {
		// Subnormal: restore the implicit bit and shift past the missing exponent.
		mant |= 1 << 52
		if 43-exp >= 64 {
			return sign, nil
		}
		shift = uint(43 - exp)
	}
	half := mant >> shift
	rest, tie := mant&(1<<shift-1), uint64(1)<<(shift-1)
	if rest > tie || (rest == tie && half&1 == 1) {
		half++ // may carry into the exponent, which is still correct
	}
	if exp > 0 {
		half += uint64(exp) << 10
	}
	return sign | uint16(half), nil //nolint:gosec // G115: the value was checked to be at most 65504, so the half fits
}

// halfValue widens a half-precision value.
func halfValue(half uint16) float64 {
	sign := 1.0
	if half&0x8000 != 0 {
		sign = -1
	}
	exp, mant := int(half>>10&0x1F), float64(half&0x3FF)
	switch exp {
	case 0:
		return sign * math.Ldexp(mant, -24)
	case 0x1F:
		if mant == 0 {
			return math.Inf(int(sign))
		}
		return math.NaN()
	}
	return sign * math.Ldexp(1024+mant, exp-25)
}

// toFloat64 accepts any JSON or Go number.
func toFloat64(input interface{}) (float64, bool) {
	switch number := input.(type) {
	case float64:
		return number, true
	case float32:
		return float64(number), true
	case int:
		return float64(number), true
	case int32:
		return float64(number), true
	case int64:
		return float64(number), true
	}
	return 0, false
}

// toInt32 reports the value, whether its type was acceptable, and whether it fit without truncation. JSON numbers arrive as float64.
func toInt32(input interface{}) (value int32, ok bool, exact bool) {
	switch number := input.(type) {
	case int:
		return int32(number), true, int64(int32(number)) == int64(number) //nolint:gosec // G115: exact reports whether the conversion lost anything
	case int32:
		return number, true, true
	case int64:
		return int32(number), true, int64(int32(number)) == number //nolint:gosec // G115: exact reports whether the conversion lost anything
	case float64:
		truncated := int32(number)
		return truncated, true, float64(truncated) == number
	}
	return 0, false, false
}
