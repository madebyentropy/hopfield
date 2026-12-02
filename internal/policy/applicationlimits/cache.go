package applicationlimits

import "errors"

// HTTPCache selects bounded, app-header-controlled response storage for one run.
// byte limits cover retained headers, keys, bodies, and in-progress captures.
type HTTPCache struct {
	Enabled       bool   `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	MaxBytes      *int64 `json:"max_bytes,omitempty" yaml:"max_bytes,omitempty"`
	MaxEntryBytes *int64 `json:"max_entry_bytes,omitempty" yaml:"max_entry_bytes,omitempty"`
	MaxEntries    *int   `json:"max_entries,omitempty" yaml:"max_entries,omitempty"`
}

func (s HTTPCache) Resolve() (bytes, entryBytes int64, entries int, err error) {
	bytes, entryBytes, entries = 32<<20, 1<<20, 1024
	if s.MaxBytes != nil {
		bytes = *s.MaxBytes
	}
	if s.MaxEntryBytes != nil {
		entryBytes = *s.MaxEntryBytes
	}
	if s.MaxEntries != nil {
		entries = *s.MaxEntries
	}
	if bytes < 1 || bytes > 9007199254740991 || entryBytes < 1 || entryBytes > bytes ||
		entries < 1 || int64(entries) > 9007199254740991 {
		err = errors.New("cache limits must be positive safe integers and max_entry_bytes must not exceed max_bytes")
	}
	return
}
