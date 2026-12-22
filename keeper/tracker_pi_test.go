package keeper

import "testing"

func TestPiTracker(t *testing.T) {
	tr, ok := NewTracker("pi")
	if !ok {
		t.Fatal("no tracker for pi")
	}
	open := func(want ...string) {
		t.Helper()
		got := tr.Pending()
		if len(got) != len(want) {
			t.Fatalf("pending %+v, want %v", got, want)
		}
		for i, id := range want {
			if got[i].RequestID != id || got[i].Line == "" || got[i].Seq == 0 {
				t.Fatalf("pending %+v, want %v", got, want)
			}
		}
	}
	tr.Out(1, []byte(`{"type":"extension_ui_request","id":"n","method":"notify","message":"x"}`))
	tr.Out(2, []byte(`{"type":"message_end","message":{"content":"\"extension_ui_request\""}}`))
	tr.Out(3, []byte(`{"type":"extension_ui_request","id":"a","method":"input","title":"t"}`))
	tr.Out(4, []byte(`{"type":"extension_ui_request","id":"b","method":"confirm","title":"t"}`))
	open("a", "b")
	tr.In([]byte(`{"type":"extension_ui_response","id":"other","value":"x"}`))
	tr.In([]byte(`{"type":"prompt","message":"\"extension_ui_response\"","id":"a"}`))
	open("a", "b")
	tr.In([]byte(`{"type":"extension_ui_response","id":"a","cancelled":true}`))
	open("b")
	tr.In([]byte(`{"type":"extension_ui_response","id":"b","confirmed":true}`))
	open()
}
