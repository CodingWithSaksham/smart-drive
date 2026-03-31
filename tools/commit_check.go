package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// CommitRule defines validation rules for commit messages
type CommitRule struct {
	MaxHeaderLength    int
	MaxBodyLineLength  int
	MinHeaderLength    int
	AllowedTypes       []string
	RequireScope       bool
	RequireDescription bool
}

// CommitMessage represents a parsed commit message
type CommitMessage struct {
	Type        string
	Scope       string
	Description string
	Body        string
	Footer      string
	Raw         string
}

// ValidationError contains details about a validation failure
type ValidationError struct {
	Code    string
	Message string
	Line    int
}

// Validator performs commit message validation
type Validator struct {
	rules  *CommitRule
	errors []ValidationError
}

// DefaultRules returns the default commit validation rules
func DefaultRules() *CommitRule {
	return &CommitRule{
		MaxHeaderLength:    100,
		MaxBodyLineLength:  100,
		MinHeaderLength:    5,
		AllowedTypes:       []string{"feat", "fix", "docs", "style", "refactor", "perf", "test", "chore", "ci", "build", "revert"},
		RequireScope:       false,
		RequireDescription: true,
	}
}

// NewValidator creates a new commit message validator
func NewValidator(rules *CommitRule) *Validator {
	if rules == nil {
		rules = DefaultRules()
	}
	return &Validator{
		rules:  rules,
		errors: []ValidationError{},
	}
}

// Parse extracts components from a raw commit message
func (v *Validator) Parse(raw string) (*CommitMessage, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("commit message cannot be empty")
	}

	lines := strings.Split(strings.TrimSpace(raw), "\n")
	header := lines[0]

	msg := &CommitMessage{
		Raw: raw,
	}

	// Parse header: type(scope): description
	headerRegex := regexp.MustCompile(`^([a-z]+)(?:\(([^)]+)\))?: (.+)$`)
	matches := headerRegex.FindStringSubmatch(header)

	if len(matches) == 0 {
		return nil, fmt.Errorf("invalid commit header format. Expected: type(scope): description")
	}

	msg.Type = matches[1]
	msg.Scope = matches[2]
	msg.Description = matches[3]

	// Parse body and footer
	if len(lines) > 1 {
		msg.Body = strings.Join(lines[1:], "\n")
	}

	return msg, nil
}

// Validate checks if a commit message meets all rules
func (v *Validator) Validate(raw string) bool {
	v.errors = []ValidationError{}

	msg, err := v.Parse(raw)
	if err != nil {
		v.errors = append(v.errors, ValidationError{
			Code:    "E001",
			Message: err.Error(),
			Line:    1,
		})
		return false
	}

	// Validate header length
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	header := lines[0]

	if len(header) > v.rules.MaxHeaderLength {
		v.errors = append(v.errors, ValidationError{
			Code:    "E002",
			Message: fmt.Sprintf("Header exceeds max length of %d (current: %d)", v.rules.MaxHeaderLength, len(header)),
			Line:    1,
		})
	}

	if len(header) < v.rules.MinHeaderLength {
		v.errors = append(v.errors, ValidationError{
			Code:    "E003",
			Message: fmt.Sprintf("Header is shorter than minimum length of %d (current: %d)", v.rules.MinHeaderLength, len(header)),
			Line:    1,
		})
	}

	if !slices.Contains(v.rules.AllowedTypes, msg.Type) {
		v.errors = append(v.errors, ValidationError{
			Code:    "E004",
			Message: fmt.Sprintf("Invalid type '%s'. Allowed types: %s", msg.Type, strings.Join(v.rules.AllowedTypes, ", ")),
			Line:    1,
		})
	}

	// Validate scope requirement
	if v.rules.RequireScope && msg.Scope == "" {
		v.errors = append(v.errors, ValidationError{
			Code:    "E005",
			Message: "Scope is required but not provided",
			Line:    1,
		})
	}

	// Validate description
	if msg.Description == "" && v.rules.RequireDescription {
		v.errors = append(v.errors, ValidationError{
			Code:    "E006",
			Message: "Description is required but not provided",
			Line:    1,
		})
	}

	// Check description starts with lowercase
	if msg.Description != "" && len(msg.Description) > 0 {
		firstChar := rune(msg.Description[0])
		if firstChar >= 'A' && firstChar <= 'Z' {
			v.errors = append(v.errors, ValidationError{
				Code:    "E007",
				Message: "Description must start with lowercase letter",
				Line:    1,
			})
		}
	}

	// Validate body line lengths
	if msg.Body != "" {
		bodyLines := strings.Split(msg.Body, "\n")
		for i, line := range bodyLines {
			if len(line) > v.rules.MaxBodyLineLength && !isFooterLine(line) {
				v.errors = append(v.errors, ValidationError{
					Code:    "E008",
					Message: fmt.Sprintf("Body line %d exceeds max length of %d (current: %d)", i+2, v.rules.MaxBodyLineLength, len(line)),
					Line:    i + 2,
				})
			}
		}
	}

	// Check for imperative mood in description (basic check)
	imperativeProhibited := []string{"added", "fixed", "changed", "removed", "updated"}
	descLower := strings.ToLower(msg.Description)
	for _, word := range imperativeProhibited {
		if strings.HasPrefix(descLower, word+" ") || descLower == word {
			v.errors = append(v.errors, ValidationError{
				Code:    "E009",
				Message: fmt.Sprintf("Use imperative mood in description (not '%s'). Prefer: '%s'", word, strings.TrimSuffix(word, "ed")),
				Line:    1,
			})
			break
		}
	}

	return len(v.errors) == 0
}

// Errors returns all validation errors
func (v *Validator) Errors() []ValidationError {
	return v.errors
}

// ErrorsAsString formats errors for display
func (v *Validator) ErrorsAsString() string {
	if len(v.errors) == 0 {
		return ""
	}

	var result strings.Builder
	result.WriteString("Commit validation failed:\n")
	for _, err := range v.errors {
		fmt.Fprintf(&result, "  [%s] Line %d: %s\n", err.Code, err.Line, err.Message)
	}
	return result.String()
}

// ReadCommitMessage reads commit message from a file or environment
func ReadCommitMessage(source string) (string, error) {
	if _, err := os.Stat(source); err == nil {
		content, err := os.ReadFile(source)
		if err != nil {
			return "", fmt.Errorf("failed to read commit message file: %w", err)
		}
		return string(content), nil
	}

	return source, nil
}

// isFooterLine checks if a line is a footer (contains key: value)
func isFooterLine(line string) bool {
	return strings.Contains(line, ": ") && !strings.HasPrefix(strings.TrimSpace(line), "- ")
}

// ExitCode returns the appropriate exit code for validation results
func exitCode(isValid bool) int {
	if isValid {
		return 0
	}
	return 1
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: %s <commit-message> [--file]\n", filepath.Base(os.Args[0]))
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  %s 'feat(auth): implement login validation'\n", filepath.Base(os.Args[0]))
		fmt.Fprintf(os.Stderr, "  %s .git/COMMIT_EDITMSG --file\n", filepath.Base(os.Args[0]))
		os.Exit(2)
	}

	commitMsg := os.Args[1]
	isFile := len(os.Args) > 2 && os.Args[2] == "--file"

	if isFile {
		msg, err := ReadCommitMessage(commitMsg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error reading commit message: %v\n", err)
			os.Exit(2)
		}
		commitMsg = msg
	}

	validator := NewValidator(DefaultRules())
	isValid := validator.Validate(commitMsg)

	if !isValid {
		fmt.Fprint(os.Stderr, validator.ErrorsAsString())
	} else {
		fmt.Println("✓ Commit message is valid")
	}

	os.Exit(exitCode(isValid))
}
