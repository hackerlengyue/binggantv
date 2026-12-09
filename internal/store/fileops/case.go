package fileops

// DirCaseSensitivity classifies whether a directory treats ASCII filename case
// as distinct.
type DirCaseSensitivity uint8

const (
	DirCaseUnknown DirCaseSensitivity = iota
	DirCaseSensitive
	DirCaseInsensitive
)
