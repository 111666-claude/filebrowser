package delegate

// StorageBackend is the interface to implement for a delegation storage.
type StorageBackend interface {
	All() ([]*Delegation, error)
	FindByUserID(id uint) ([]*Delegation, error)
	FindByOwnerID(id uint) ([]*Delegation, error)
	Get(id uint) (*Delegation, error)
	Save(d *Delegation) error
	Delete(id uint) error
}

// Storage is a storage.
type Storage struct {
	back StorageBackend
}

// NewStorage creates a delegations storage from a backend.
func NewStorage(back StorageBackend) *Storage {
	return &Storage{back: back}
}

// All wraps a StorageBackend.All.
func (s *Storage) All() ([]*Delegation, error) {
	return s.back.All()
}

// FindByUserID wraps a StorageBackend.FindByUserID.
func (s *Storage) FindByUserID(id uint) ([]*Delegation, error) {
	return s.back.FindByUserID(id)
}

// FindByOwnerID wraps a StorageBackend.FindByOwnerID.
func (s *Storage) FindByOwnerID(id uint) ([]*Delegation, error) {
	return s.back.FindByOwnerID(id)
}

// Get wraps a StorageBackend.Get.
func (s *Storage) Get(id uint) (*Delegation, error) {
	return s.back.Get(id)
}

// Save wraps a StorageBackend.Save.
func (s *Storage) Save(d *Delegation) error {
	return s.back.Save(d)
}

// Delete wraps a StorageBackend.Delete.
func (s *Storage) Delete(id uint) error {
	return s.back.Delete(id)
}
