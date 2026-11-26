package maas

// SetChunkHook installs f to run after each forwarded stream chunk (nil
// removes it). Tests only.
func SetChunkHook(f func()) {
	if f == nil {
		testHookChunk.Store(nil)
		return
	}
	testHookChunk.Store(&f)
}
