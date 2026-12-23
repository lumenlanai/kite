package addon

import "slices"

// SecretMethods lists the ways to connect by entering a secret.
func (m *Manifest) SecretMethods() []ConnectMethod {
	return slices.DeleteFunc(m.ConnectMethods(), func(c ConnectMethod) bool { return c.Type != "secret" })
}

// CredentialSpec describes what a connection holds in the shape of the 1.0/1.1
// declaration, whichever protocol declared it. method picks among several
// secret methods; empty takes the recommended one. Nil when the plugin takes no
// secret and no first-party ticket.
func (m *Manifest) CredentialSpec(method string) *Credentials {
	if m.Connect == nil {
		return m.Credentials
	}
	if m.Connect.FirstParty != nil {
		return &Credentials{FirstParty: m.Connect.FirstParty}
	}
	for _, c := range m.SecretMethods() {
		if method == "" || c.ID == method {
			return &Credentials{Type: c.CredentialType, Fields: c.Fields, Help: c.Help, Header: c.Delivery.Header}
		}
	}
	return nil
}

// TakesConnection reports whether a member's account or secret is needed.
func (m *Manifest) TakesConnection() bool { return len(m.ConnectMethods()) != 0 }
