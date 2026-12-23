package mcpserver

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestUnmarshalArgs(t *testing.T) {
	type args struct {
		Direct bool     `json:"direct"`
		Grid   *bool    `json:"grid"`
		Limit  int      `json:"limit"`
		Hours  float64  `json:"idle_hours"`
		Names  []string `json:"names"`
		Text   string   `json:"text"`
	}
	yes := true
	want := args{true, &yes, 3, 1.5, []string{"a", "b"}, "true"}
	for _, in := range []string{
		`{"direct":true,"grid":true,"limit":3,"idle_hours":1.5,"names":["a","b"],"text":"true","other":"x"}`,
		`{"direct":"true","grid":"true","limit":"3","idle_hours":"1.5","names":"[\"a\",\"b\"]","text":"true"}`,
	} {
		var got args
		if err := unmarshalArgs(json.RawMessage(in), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{`{"direct":"maybe"}`, `{"limit":"many"}`, `{"names":"a"}`, `[]`} {
		var got args
		if err := unmarshalArgs(json.RawMessage(bad), &got); err == nil {
			t.Errorf("%s was taken: %+v", bad, got)
		}
	}
}
