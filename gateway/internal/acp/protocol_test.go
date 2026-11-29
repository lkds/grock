package acp

import (
	"encoding/json"
	"testing"
)

func TestPermissionResultWireFormat(t *testing.T) {
	selected, err := json.Marshal(NewPermissionResult("allow", false))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(selected), `{"outcome":{"outcome":"selected","optionId":"allow"}}`; got != want {
		t.Errorf("selected result = %s, want %s", got, want)
	}
	cancelled, err := json.Marshal(NewPermissionResult("", true))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(cancelled), `{"outcome":{"outcome":"cancelled"}}`; got != want {
		t.Errorf("cancelled result = %s, want %s", got, want)
	}
}

func TestInitializeParamsWireFormat(t *testing.T) {
	raw, err := json.Marshal(DefaultInitializeParams("grock-gateway", "1.0.0"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	caps, ok := decoded["clientCapabilities"].(map[string]any)
	if !ok {
		t.Fatalf("clientCapabilities missing: %s", raw)
	}
	if caps["terminal"] != false {
		t.Errorf("terminal = %v, want false", caps["terminal"])
	}
	fs, ok := caps["fs"].(map[string]any)
	if !ok {
		t.Fatalf("fs capability missing: %s", raw)
	}
	if fs["readTextFile"] != false || fs["writeTextFile"] != false {
		t.Errorf("fs = %+v", fs)
	}
	if decoded["protocolVersion"] != float64(1) {
		t.Errorf("protocolVersion = %v", decoded["protocolVersion"])
	}
}

func TestRequestIDRawMessageRoundTrip(t *testing.T) {
	for _, id := range []string{`"1"`, `42`} {
		req := Request{JSONRPC: "2.0", ID: json.RawMessage(id), Method: "session/prompt", Params: json.RawMessage(`{}`)}
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		var decoded Incoming
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if string(decoded.ID) != id {
			t.Errorf("id round trip = %s, want %s", decoded.ID, id)
		}
	}
}
