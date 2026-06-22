package matching

import "errors"

var (
	ErrInvalidQuantity = errors.New("quantity must be positive")
	ErrInvalidPrice    = errors.New("limit order price must be positive")
	ErrPairNotFound    = errors.New("trading pair not found")
)
