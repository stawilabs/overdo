package repository

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestQueryLogLeavesOutValues(t *testing.T) {
	var l logger.Interface = quietLogger{logger.Discard}
	for _, lg := range []logger.Interface{l, l.LogMode(logger.Info)} {
		filter, ok := lg.(gorm.ParamsFilter)
		require.True(t, ok, "gorm asks the logger to filter what it logs")
		sql, params := filter.ParamsFilter(t.Context(), "INSERT INTO t VALUES ($1)", "what a person wrote")
		require.Equal(t, "INSERT INTO t VALUES ($1)", sql)
		require.Empty(t, params)
	}
}
