package table

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// The wire shape of every entity is a plain struct of string/bool properties that
// aztables marshals to JSON. Money and other int64/int values are carried as DECIMAL
// STRINGS, never bare JSON numbers: a JSON number with no @odata.type is interpreted by
// the Table service as Edm.Int32 (or Edm.Double when it overflows int32), which would
// silently truncate or lose precision on a large int64 µUSD balance. Strings round-trip
// int64 losslessly. On read we json.Unmarshal resp.Value into the struct (the
// odata.* / Timestamp metadata properties are simply ignored).

func marshalEntity(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("tablestore: marshal entity: %w", err)
	}
	return b, nil
}

func unmarshalEntity(data []byte, v any) error {
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("tablestore: unmarshal entity: %w", err)
	}
	return nil
}

// itoa / atoi convert an int64 to/from its decimal-string property form.
func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func atoi(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	return strconv.ParseInt(s, 10, 64)
}
