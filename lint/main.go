// Command lint holds the rules past bugs taught us, for go vet:
//
//	go build -o /tmp/lint . && go vet -vettool=/tmp/lint ./...
//
// An exception is said where it is: a comment "lint:<rule> <reason>" on the
// line or on the one above. Without a reason it does not count.
package main

import "golang.org/x/tools/go/analysis/unitchecker"

func main() {
	unitchecker.Main(storeErr, orderBy, bodyLimit, testClock, keepAlive, foreignVar, childOutput, lostReason)
}
