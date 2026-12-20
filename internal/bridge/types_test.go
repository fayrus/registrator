package bridge

import "net/url"

type fakeFactory struct{}

func (f *fakeFactory) New(_ *url.URL) (RegistryAdapter, error) {
	return &fakeAdapter{}, nil
}

type fakeAdapter struct{}

func (f *fakeAdapter) Ping() error {
	return nil
}
func (f *fakeAdapter) Register(_ *Service) error {
	return nil
}
func (f *fakeAdapter) Deregister(_ *Service) error {
	return nil
}
func (f *fakeAdapter) Refresh(_ *Service) error {
	return nil
}
func (f *fakeAdapter) Services() ([]*Service, error) {
	return nil, nil
}
