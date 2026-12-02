package applicationlimits

import "testing"

func TestHTTPCacheLimits(t *testing.T) {
	bytes, entry, entries, err := (HTTPCache{}).Resolve()
	if err != nil || bytes != 32<<20 || entry != 1<<20 || entries != 1024 {
		t.Fatal("cache defaults changed", bytes, entry, entries, err)
	}
	for _, settings := range []HTTPCache{
		{MaxBytes: new(int64(0))}, {MaxBytes: new(int64(-1))},
		{MaxEntryBytes: new(int64(0))}, {MaxEntries: new(0)},
		{MaxBytes: new(int64(512)), MaxEntryBytes: new(int64(1024))},
		{MaxBytes: new(int64(9007199254740992))},
	} {
		if _, _, _, err := settings.Resolve(); err == nil {
			t.Fatal("invalid limits accepted even while disabled", settings)
		}
	}
}
