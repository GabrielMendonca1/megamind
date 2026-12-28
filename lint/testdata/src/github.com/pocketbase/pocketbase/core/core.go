package core

type Record struct{}

type App interface {
	Save(*Record) error
	FindRecordById(collection, id string) (*Record, error)
}
