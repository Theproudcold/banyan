package protocol

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestNegotiationVectors(t *testing.T) {
	for _, tc := range []struct {
		wire   string
		binary bool
		want   Negotiation
		bad    bool
	}{
		{`{"node_id":"old"}`, true, Negotiation{}, false},
		{`{"protocol_version":2,"min_protocol_version":2}`, true, Negotiation{}, true},
		{`{"protocol_version":1,"features":["chunked_transfer"]}`, true, Negotiation{ProtocolVersion: 1, MinProtocolVersion: 1}, false},
		{`{"protocol_version":1,"features":["chunked_transfer","binary_payload","resume"]}`, false, Negotiation{ProtocolVersion: 1, MinProtocolVersion: 1}, false},
		{`{"protocol_version":2,"min_protocol_version":1,"features":["future","chunked_transfer","binary_payload","resume"],"chunk_size":1048576}`, true, Offer(), false},
		{`{"protocol_version":1,"features":["binary_payload","chunked_transfer"],"chunk_size":32768}`, true, Negotiation{1, 1, []string{Chunked, Binary}, 32768}, false},
	} {
		var node NodeInfo
		if err := json.Unmarshal([]byte(tc.wire), &node); err != nil {
			t.Fatal(err)
		}
		got, err := node.Negotiation.Select(tc.binary)
		if errors.Is(err, ErrVersion) != tc.bad || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s got %+v %v", tc.wire, got, err)
		}
	}
	raw, _ := json.Marshal(PauseState{Negotiation: Offer()})
	var legacy struct {
		GlobalPaused bool `json:"global_paused"`
	}
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatal(err)
	}
}
