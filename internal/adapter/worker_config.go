package adapter

import "io"

const workerConfigLimit = 1 << 20

// Bound reads before decoding, including files that grow after the size check.
func readWorkerConfigFile(path string) ([]byte, error) {
	f, err := openWorkerRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() > workerConfigLimit {
		return nil, execUnsupported("configuration file exceeds limit or is unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(f, workerConfigLimit+1))
	if err != nil || len(data) > workerConfigLimit {
		return nil, execUnsupported("configuration file exceeds limit or is unavailable")
	}
	return data, nil
}
