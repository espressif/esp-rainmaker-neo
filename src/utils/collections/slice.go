// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package collections

import "slices"

func Contains[T comparable](slice []T, item T) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

// SlicesEqual checks if two slices contain the same elements (order doesn't matter)
// This is essentially set equality for slices
func SlicesEqual[T comparable](slice1, slice2 []T) bool {
	if len(slice1) != len(slice2) {
		return false
	}

	// Create map for O(1) lookup
	elementMap := make(map[T]bool)
	for _, element := range slice1 {
		elementMap[element] = true
	}

	// Check if all elements in slice2 exist in slice1
	for _, element := range slice2 {
		if !elementMap[element] {
			return false
		}
	}

	return true
}

// Union is the entries of every list in order, each once: Union([a b], [b c]) -> [a b c].
func Union[T comparable](lists ...[]T) []T {
	return Unique(slices.Concat(lists...))
}

// Difference is the entries of a that b lacks: Difference([a b], [b]) -> [a].
func Difference[T comparable](a, b []T) []T {
	var out []T
	for _, item := range a {
		if !Contains(b, item) {
			out = append(out, item)
		}
	}
	return out
}

// Unique is items in their original order, each value once: Unique([b a b]) -> [b a].
func Unique[T comparable](items []T) []T {
	seen := make(map[T]bool, len(items))
	var unique []T
	for _, item := range items {
		if !seen[item] {
			seen[item] = true
			unique = append(unique, item)
		}
	}
	return unique
}
