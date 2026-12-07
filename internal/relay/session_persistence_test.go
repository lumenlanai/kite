package relay

func sessionMutationOK(changed bool, err error) bool {
	if err != nil {
		panic(err)
	}
	return changed
}
