package logger

import (
	"os"

	"github.com/badsectorlabs/go-log"
)

var Logger *log.Logger

func InitLogger(verbose bool) {
	if verbose {
		Logger = log.New(os.Stderr).WithDebug()
	} else {
		Logger = log.New(os.Stderr).WithoutTimestamp().WithoutCaller()
	}
}
