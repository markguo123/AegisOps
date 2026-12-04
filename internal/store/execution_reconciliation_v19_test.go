package store

import "testing"

func TestExecutionRecovery(t *testing.T) {
	runExecutionRecovery(t, chatStoreOf(t).(*dbStore))
}