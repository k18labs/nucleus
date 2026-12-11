package policy

import "testing"

func FuzzDecodeUnbound(f *testing.F) {
	f.Add([]byte(`{"op":"true"}`))
	f.Add([]byte(`{"op":"and","children":[{"op":"true"},{"op":"false"}]}`))
	f.Add([]byte(`{"op":"eq","field":"record.owner_id","value":{"kind":"string","string":"user-1"}}`))
	f.Add([]byte(`{"op":"eq","op":"true"}`))
	f.Add([]byte(`{"op":"not","children":[{"op":"not","children":[{"op":"true"}]}]}`))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, _ = DecodeUnbound(raw)
	})
}
