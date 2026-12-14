package definitions

import (
	"encoding/json"
	"fmt"
)

// FieldInstance is a struct that represents a field instance.
type FieldInstance struct {
	FieldName string
	*FieldInfo
	FieldHeader *FieldHeader
	Ordinal     int32
}

// FieldInfo is a struct that represents the field info.
type FieldInfo struct {
	Nth            int32     `json:"nth"`
	IsVLEncoded    bool      `json:"isVLEncoded"`
	IsSerialized   bool      `json:"isSerialized"`
	IsSigningField bool      `json:"isSigningField"`
	Type           string    `json:"type"`
	Meta           MetaFlags `json:"meta"`
}

// MetaFlags are rippled's per-field SField metadata flags: which sections of
// transaction metadata record the field, plus rendering hints.
type MetaFlags uint8

// Metadata flags, valued as rippled's SField::kSmd* constants.
const (
	MetaNever         MetaFlags = 0x00
	MetaChangeOrig    MetaFlags = 0x01
	MetaChangeNew     MetaFlags = 0x02
	MetaDeleteFinal   MetaFlags = 0x04
	MetaCreate        MetaFlags = 0x08
	MetaAlways        MetaFlags = 0x10
	MetaBaseTen       MetaFlags = 0x20
	MetaPseudoAccount MetaFlags = 0x40
	MetaNeedsAsset    MetaFlags = 0x80
	MetaDefault                 = MetaChangeOrig | MetaChangeNew | MetaDeleteFinal | MetaCreate
)

// FieldHeader is a struct that represents the field header.
type FieldHeader struct {
	TypeCode  int32
	FieldCode int32
}

type fieldInstanceMap map[string]*FieldInstance

// UnmarshalJSON decodes the FIELDS array of `[name, fieldInfo]` pairs from
// definitions.json into a flat name -> FieldInstance map.
func (fi *fieldInstanceMap) UnmarshalJSON(data []byte) error {
	var pairs []json.RawMessage
	if err := json.Unmarshal(data, &pairs); err != nil {
		return fmt.Errorf("FIELDS: %w", err)
	}
	m := make(fieldInstanceMap, len(pairs))
	for i, raw := range pairs {
		var pair [2]json.RawMessage
		if err := json.Unmarshal(raw, &pair); err != nil {
			return fmt.Errorf("FIELDS[%d]: %w", i, err)
		}
		var name string
		if err := json.Unmarshal(pair[0], &name); err != nil {
			return fmt.Errorf("FIELDS[%d].name: %w", i, err)
		}
		info := &FieldInfo{}
		if err := json.Unmarshal(pair[1], info); err != nil {
			return fmt.Errorf("FIELDS[%d].info (%q): %w", i, name, err)
		}
		m[name] = &FieldInstance{
			FieldName: name,
			FieldInfo: info,
			Ordinal:   info.Nth,
		}
	}
	*fi = m
	return nil
}
