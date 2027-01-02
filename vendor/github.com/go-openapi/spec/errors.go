// SPDX-FileCopyrightText: Copyright 2015-2025 go-swagger maintainers
// SPDX-License-Identifier: Apache-2.0

package spec

import "errors"

// Error codes.
var (
	// ErrUnknownTypeForReference indicates that a resolved reference was found in an unsupported container type.
	ErrUnknownTypeForReference = errors.New("unknown type for the resolved reference")

	// ErrResolveRefNeedsAPointer indicates that a $ref target must be a valid JSON pointer.
	ErrResolveRefNeedsAPointer = errors.New("resolve ref: target needs to be a pointer")

	// ErrDerefUnsupportedType indicates that a resolved reference was found in an unsupported container type.
	// At the moment, $ref are supported only inside: schemas, parameters, responses, path items.
	ErrDerefUnsupportedType = errors.New("deref: unsupported type")

	// ErrExpandUnsupportedType indicates that $ref expansion is attempted on some invalid type.
	ErrExpandUnsupportedType = errors.New("expand: unsupported type. Input should be of type *Parameter or *Response")

	// ErrExpandTooManyNodes indicates that $ref expansion exceeded the maximum number of schema nodes
	// allowed for a single expansion (see ExpandOptions.MaxExpansionNodes).
	//
	// This is a safeguard against maliciously crafted specifications that expand to an exponential
	// number of nodes from a small input (a $ref amplification / "billion laughs" style attack).
	ErrExpandTooManyNodes = errors.New("expand: too many schema nodes: expansion budget exceeded (see ExpandOptions.MaxExpansionNodes)")

	// ErrSpec is an error raised by the spec package.
	ErrSpec = errors.New("spec error")
)

// UnresolvedRefError is returned when a $ref can't be resolved.
//
// The functions that resolve or expand a $ref may return it wrapped. Use [errors.As] to find which $ref failed:
// this may be a $ref nested in the expanded object, or in another document.
type UnresolvedRefError struct {
	// Ref is the $ref that failed.
	Ref Ref

	// Base is the normalized location of the document that holds the $ref, e.g. "file:///specs/swagger.json".
	// A relative $ref is resolved from there.
	//
	// When [ExpandOptions].RelativeBase is not set, this is a placeholder in the current directory.
	// Base is empty for an error from [ResolveRef].
	Base string

	// Err is the cause, e.g. a missing file or a missing key in the document.
	Err error
}

// Error returns the message of the cause.
func (e *UnresolvedRefError) Error() string {
	return e.Err.Error()
}

// Unwrap returns the cause.
func (e *UnresolvedRefError) Unwrap() error {
	return e.Err
}
