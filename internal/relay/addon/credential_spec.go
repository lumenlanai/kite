package addon

import "slices"

// SecretMethods lists the ways to connect by entering a secret.
func (m *Manifest) SecretMethods() []ConnectMethod {
	return slices.DeleteFunc(m.ConnectMethods(), func(c ConnectMethod) bool { return c.Type != "secret" })
}

// SecretMethod finds the secret method a connection was made with. A row that
// names none, or the one a 1.0/1.1 credentials block reads as, refers to the
// only secret method; with several it has to be connected again. A method that
// really has the id comes first (compat: T-24).
func (m *Manifest) SecretMethod(id string) (ConnectMethod, bool) {
	methods := m.SecretMethods()
	if i := slices.IndexFunc(methods, func(c ConnectMethod) bool { return c.ID == id }); i >= 0 {
		return methods[i], true
	}
	if (id == "" || id == "default") && len(methods) == 1 {
		return methods[0], true
	}
	return ConnectMethod{}, false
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
	c, ok := m.SecretMethod(method)
	if methods := m.SecretMethods(); method == "" && len(methods) != 0 {
		c, ok = methods[0], true
	}
	if !ok {
		return nil
	}
	return &Credentials{Type: c.CredentialType, Fields: c.Fields, Help: c.Help, Header: c.Delivery.Header}
}

// TakesConnection reports whether a member's account or secret is needed.
func (m *Manifest) TakesConnection() bool { return len(m.ConnectMethods()) != 0 }
