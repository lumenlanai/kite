package localauth

import "testing"

func TestSecretHashRoundTrip(t *testing.T) {
	const pin = "123456"
	// Produced by hashPIN at baseline 8c7a5c9b2 in CI run 45935556459.
	const baselinePHC = "$argon2id$v=19$m=19456,t=2,p=1$Nve64oA7HI1PeXUFwM9SVA$2+3XfHNYqDiZTsM8nF/vLptEk5NqXHBvr0rSnBMa2z8"
	fresh, err := HashSecret(pin)
	if err != nil {
		t.Fatal(err)
	}
	for _, phc := range []string{baselinePHC, fresh} {
		if !VerifySecret(phc, pin) {
			t.Error("correct test PIN was rejected")
		}
		if VerifySecret(phc, "654321") {
			t.Error("incorrect test PIN was accepted")
		}
	}
	for _, malformed := range []string{"", "not-a-phc", "$argon2id$v=19$m=19456,t=0,p=1$YQ$Yg"} {
		if VerifySecret(malformed, pin) {
			t.Errorf("accepted malformed PHC %q", malformed)
		}
	}
}
