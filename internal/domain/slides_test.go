package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSlideSectionsKeepTheirPosition(t *testing.T) {
	require.Equal(t, []LayoutSection{{Page: 2, Text: "Second\n\nslide"}, {Page: 5, Text: "Fifth"}},
		SlideSections(SlideBreak+"Second\n\nslide"+SlideBreak+SlideBreak+" \n"+SlideBreak+"Fifth"+SlideBreak))
	require.Empty(t, SlideSections(""))
}
