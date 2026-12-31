package checks

import (
	"iter"
	"maps"
)

func BuiltinCheckNames() iter.Seq[string] {
	return maps.Keys(checkSpecByName)
}
