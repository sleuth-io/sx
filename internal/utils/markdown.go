package utils

import (
	"regexp"
	"strings"
)

// MarkdownSection represents a parsed section from a markdown file
type MarkdownSection struct {
	Heading string // The heading text (without ## prefix)
	Content string // The section content (including any sub-headings)
	Level   int    // Heading level (2 for ##, 3 for ###, etc.)
}

var headingRegex = regexp.MustCompile(`^(#{2,6})\s+(.+)$`)

// fenceTracker follows CommonMark fenced code blocks line by line so that a
// "## " line inside a ``` or ~~~ block is not mistaken for a heading.
type fenceTracker struct {
	char byte // fence character of the open block, 0 when outside a block
	size int  // length of the opening fence
}

// inCode reports whether line is part of a fenced code block (an opening
// fence, its contents, or its closing fence), updating the tracker's state.
func (f *fenceTracker) inCode(line string) bool {
	char, size, rest, ok := parseFence(line)
	if f.char == 0 {
		// A backtick fence's info string may not contain backticks.
		if ok && (char == '~' || !strings.ContainsRune(rest, '`')) {
			f.char, f.size = char, size
			return true
		}
		return false
	}
	// A closing fence uses the same character, is at least as long as the
	// opening one, and has nothing but whitespace after it.
	if ok && char == f.char && size >= f.size && strings.TrimSpace(rest) == "" {
		f.char, f.size = 0, 0
	}
	return true
}

// parseFence reports whether line starts with a code fence: up to three
// spaces of indentation, then three or more backticks or tildes.
func parseFence(line string) (char byte, size int, rest string, ok bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || len(trimmed) < 3 {
		return 0, 0, "", false
	}
	char = trimmed[0]
	if char != '`' && char != '~' {
		return 0, 0, "", false
	}
	for size < len(trimmed) && trimmed[size] == char {
		size++
	}
	if size < 3 {
		return 0, 0, "", false
	}
	return char, size, trimmed[size:], true
}

// ParseMarkdownSections extracts ## sections from markdown content.
// Returns empty slice for empty content or content without ## headings.
// Sub-headings (###, ####, etc.) are included in their parent section's content.
func ParseMarkdownSections(content string) []MarkdownSection {
	if content == "" {
		return []MarkdownSection{}
	}

	var sections []MarkdownSection
	lines := strings.Split(content, "\n")
	var currentSection *MarkdownSection
	var currentContent strings.Builder
	var fence fenceTracker

	for i, line := range lines {
		if fence.inCode(line) {
			if currentSection != nil {
				currentContent.WriteString(line)
				if i < len(lines)-1 {
					currentContent.WriteString("\n")
				}
			}
			continue
		}
		if match := headingRegex.FindStringSubmatch(line); match != nil {
			level := len(match[1])
			heading := strings.TrimSpace(match[2])

			// Only treat ## (level 2) as top-level sections
			if level == 2 {
				// Save previous section
				if currentSection != nil {
					currentSection.Content = strings.TrimSpace(currentContent.String())
					sections = append(sections, *currentSection)
				}

				// Start new section
				currentSection = &MarkdownSection{
					Heading: heading,
					Level:   level,
				}
				currentContent.Reset()
			} else if currentSection != nil {
				// Include sub-headings in current section
				currentContent.WriteString(line)
				currentContent.WriteString("\n")
			}
		} else if currentSection != nil {
			currentContent.WriteString(line)
			if i < len(lines)-1 {
				currentContent.WriteString("\n")
			}
		}
	}

	// Save last section
	if currentSection != nil {
		currentSection.Content = strings.TrimSpace(currentContent.String())
		sections = append(sections, *currentSection)
	}

	return sections
}

// RemoveMarkdownSections removes specified sections from markdown content
func RemoveMarkdownSections(content string, headingsToRemove []string) string {
	// Build a set of headings to remove
	removeSet := make(map[string]bool)
	for _, h := range headingsToRemove {
		removeSet[h] = true
	}

	lines := strings.Split(content, "\n")
	var result []string
	var skipUntilNextH2 bool
	var fence fenceTracker

	for _, line := range lines {
		if fence.inCode(line) {
			if !skipUntilNextH2 {
				result = append(result, line)
			}
			continue
		}
		if match := headingRegex.FindStringSubmatch(line); match != nil {
			level := len(match[1])
			heading := strings.TrimSpace(match[2])

			if level == 2 {
				// Check if this h2 should be removed
				if removeSet[heading] {
					skipUntilNextH2 = true
					continue
				}
				skipUntilNextH2 = false
			}
		}

		if !skipUntilNextH2 {
			result = append(result, line)
		}
	}

	return CleanupMarkdownSpacing(strings.Join(result, "\n"))
}

// CleanupMarkdownSpacing reduces multiple consecutive blank lines to a maximum of two
func CleanupMarkdownSpacing(content string) string {
	// Replace 3+ consecutive newlines with 2
	for strings.Contains(content, "\n\n\n") {
		content = strings.ReplaceAll(content, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(content) + "\n"
}
