package wirejson_test

import (
	"strings"
	"testing"

	"github.com/ruhuang2001/execlet/internal/wirejson"
)

func TestLegacyWireEncoding(t *testing.T) {
	data, err := wirejson.Marshal(struct {
		Text  string
		Names []string
		Count int `json:",omitempty"`
	}{Text: "<&\xff"})
	if err != nil || string(data) != `{"Text":"\u003c\u0026�","Names":null}` {
		t.Fatalf("encoded %s, error %v", data, err)
	}
}

func TestLegacyWireDecoding(t *testing.T) {
	const input = `{"name":"alpha","NAME":"beta","future":true}`
	for _, decode := range []func(any) error{
		func(v any) error { return wirejson.Unmarshal([]byte(input), v) },
		func(v any) error { return wirejson.Read(strings.NewReader(input), v) },
	} {
		var value struct{ Name string }
		if err := decode(&value); err != nil || value.Name != "beta" {
			t.Fatalf("decoded %+v, error %v", value, err)
		}
	}
}
