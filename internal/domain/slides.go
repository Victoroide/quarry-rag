package domain

import "strings"

// SlideSections returns the slides in the stored text of a presentation. The page of a
// section is the position of its slide in the file, and slides without text are left out.
func SlideSections(text string) []LayoutSection {
	var sections []LayoutSection
	for i, slide := range strings.Split(text, SlideBreak) {
		if strings.TrimSpace(slide) != "" {
			sections = append(sections, LayoutSection{Page: i + 1, Text: slide})
		}
	}
	return sections
}
