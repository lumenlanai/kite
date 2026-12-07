package cryptobox

// RelayHost supplies the relay's configured box to a storage or application provider.
type RelayHost interface {
	SecretBox() *SecretBox
}
