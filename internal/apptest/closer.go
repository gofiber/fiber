package apptest

// Closer is called when it is closed, as an app closes a value of a request.
type Closer func()

// Close calls c.
func (c Closer) Close() error {
	c()
	return nil
}
