package localfolder

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsNetworkPath(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{`\\nas\share\docs`, true},
		{`\\?\UNC\nas\share\docs`, true},
		{`//nas/share/docs`, true},
		{`C:\docs`, false},
		{`\\?\C:\docs`, false},
	} {
		assert.Equal(t, tc.want, isNetworkPath(tc.path), tc.path)
	}
}
