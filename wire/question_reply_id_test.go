package wire

import "testing"

func TestQuestionReplyIDIncludesNamespacedWait(t *testing.T) {
	for _, wait := range []string{"ask-opaque", "q:call_async-17"} {
		id, err := ReplyDeliveryID(wait, 2)
		if err != nil {
			t.Fatal(err)
		}
		got, n, err := ParseReplyDeliveryID(id)
		if err != nil || got != wait || n != 2 {
			t.Fatalf("reply identity %q: %q %d %v", id, got, n, err)
		}
	}
	for _, wait := range []string{"q:", "q:a:b", "other:call", "q:call\n", "q:has space"} {
		if _, err := ReplyDeliveryID(wait, 1); err == nil {
			t.Fatalf("invalid wait accepted: %q", wait)
		}
	}
	for _, id := range []string{"reply:q:call:01", "reply:q:call:0", "reply:q:call:-1", "reply:q:call:2:3"} {
		if _, _, err := ParseReplyDeliveryID(id); err == nil {
			t.Fatalf("invalid delivery accepted: %q", id)
		}
	}
}
