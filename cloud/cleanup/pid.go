package cleanup

import "os"

func processID() int { return os.Getpid() }
