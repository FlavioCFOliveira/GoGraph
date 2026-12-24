package testfw

import "sync/atomic"

// failures counts the failed tests of this process (every Env whose test
// failed, subtests included). [Begin] skips new tests once it reaches
// GOGRAPH_TEST_MAXFAILURES, so a long randomised run stops after the budget.
var failures atomic.Int64
