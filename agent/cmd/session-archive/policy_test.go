package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestProductionBigLimitIsTheSharedHundredMiBBound(t *testing.T) {
	t.Parallel()
	a := newArchiver(Store{}, ompBinary, true, defaultMinAge)

	assert.Equal(t, int64(100<<20), a.BigLimit, "100 MiB stays, one byte more is archived")
}
