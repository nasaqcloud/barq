package revalidate

import "os"

func makeShortDir() (string, error) { return os.MkdirTemp("/tmp", "brv") }
func removeAll(d string)            { os.RemoveAll(d) }
