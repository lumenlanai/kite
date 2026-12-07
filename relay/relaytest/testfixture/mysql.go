package testfixture

import "sync"

// DatabaseCreations serializes creation of a test schema and shares its result.
type DatabaseCreations struct {
	creations sync.Map
}

type databaseCreation struct {
	once sync.Once
	err  error
}

func (d *DatabaseCreations) Once(server, name string, create func() error) error {
	key := struct{ Server, Name string }{server, name}
	current, _ := d.creations.LoadOrStore(key, &databaseCreation{})
	creation := current.(*databaseCreation)
	creation.once.Do(func() {
		creation.err = create()
	})
	return creation.err
}
