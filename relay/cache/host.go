package cache

// RegistryHost gives plugins the live registry used by core cache verification.
type RegistryHost interface {
	CacheRegistry() *Registry
}

// ExternalRegistryHost binds external facts to the same live registry as core quotas.
type ExternalRegistryHost interface {
	ExternalRegistrySB() *Registry
	BindExternalQuotaSB(*Registry)
	ForgetExternalOwnerSB(owner string)
}
