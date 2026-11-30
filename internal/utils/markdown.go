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

// codeLines marks which lines belong to a fenced code block (``` or ~~~),
// so a "## " line inside one is not mistaken for a heading.
//
// It follows CommonMark with one deliberate difference: an opening fence that
// is never closed is treated as plain text rather than running to the end of
// the file. Otherwise one forgotten closing fence would swallow every later
// section, and removing that section would wipe the rest of the file.
func codeLines(lines []string) []bool {
	inCode := make([]bool, len(lines))
	for i := 0; i < len(lines); i++ {
		char, size, rest, ok := parseFence(lines[i])
		// A backtick fence's info string may not contain backticks.
		if !ok || (char == '`' && strings.ContainsRune(rest, '`')) {
			continue
		}
		closing := -1
		for j := i + 1; j < len(lines); j++ {
			// A closing fence uses the same character, is at least as long as
			// the opening one, and has nothing but whitespace after it.
			c, n, r, isFence := parseFence(lines[j])
			if isFence && c == char && n >= size && strings.TrimSpace(r) == "" {
				closing = j
				break
			}
		}
		if closing < 0 {
			continue // unclosed: plain text
		}
		for k := i; k <= closing; k++ {
			inCode[k] = true
		}
		i = closing
	}
	return inCode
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
	inCode := codeLines(lines)

	for i, line := range lines {
		if inCode[i] {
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
	inCode := codeLines(lines)

	for i, line := range lines {
		if inCode[i] {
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
