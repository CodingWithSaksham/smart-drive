package main

import (
	"strings"
	"testing"
)

func TestParseValidConventionalCommit(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		expectedType  string
		expectedDesc  string
		expectedScope string
	}{
		{
			name:          "feat with scope",
			input:         "feat(auth): implement login validation",
			expectedType:  "feat",
			expectedDesc:  "implement login validation",
			expectedScope: "auth",
		},
		{
			name:          "fix without scope",
			input:         "fix: resolve null pointer exception",
			expectedType:  "fix",
			expectedDesc:  "resolve null pointer exception",
			expectedScope: "",
		},
		{
			name:          "docs with scope",
			input:         "docs(readme): update installation steps",
			expectedType:  "docs",
			expectedDesc:  "update installation steps",
			expectedScope: "readme",
		},
		{
			name:          "perf with complex scope",
			input:         "perf(core-api): optimize database queries",
			expectedType:  "perf",
			expectedDesc:  "optimize database queries",
			expectedScope: "core-api",
		},
	}

	validator := NewValidator(DefaultRules())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, err := validator.Parse(tt.input)
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			if msg.Type != tt.expectedType {
				t.Errorf("Type mismatch: expected %q, got %q", tt.expectedType, msg.Type)
			}
			if msg.Description != tt.expectedDesc {
				t.Errorf("Description mismatch: expected %q, got %q", tt.expectedDesc, msg.Description)
			}
			if msg.Scope != tt.expectedScope {
				t.Errorf("Scope mismatch: expected %q, got %q", tt.expectedScope, msg.Scope)
			}
		})
	}
}

func TestParseInvalidFormat(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"missing colon", "feat implement login"},
		{"missing type", ": implement login"},
		{"uppercase type", "Feat: implement login"},
		{"invalid type format", "feat[auth]: implement login"},
		{"empty message", ""},
		{"whitespace only", "   \n   "},
		{"missing description", "feat(auth):"},
		{"missing description with space", "feat(auth): "},
	}

	validator := NewValidator(DefaultRules())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := validator.Parse(tt.input)
			if err == nil {
				t.Errorf("Expected parse error for invalid format, but got none")
			}
		})
	}
}

// ===== Validation Tests =====

func TestValidateHeaderLength(t *testing.T) {
	rules := DefaultRules()
	rules.MaxHeaderLength = 50
	validator := NewValidator(rules)

	tests := []struct {
		name       string
		input      string
		shouldFail bool
	}{
		{
			name:       "valid length",
			input:      "feat(auth): implement login",
			shouldFail: false,
		},
		{
			name:       "exceeds max length",
			input:      "feat(auth): implement login validation with very long description that exceeds the limit",
			shouldFail: true,
		},
		{
			name:       "exactly at max length",
			input:      "feat(auth): implement login validation system",
			shouldFail: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isValid := validator.Validate(tt.input)
			if isValid == tt.shouldFail {
				t.Errorf("Expected shouldFail=%v, but got isValid=%v", tt.shouldFail, isValid)
			}
		})
	}
}

func TestValidateMinHeaderLength(t *testing.T) {
	rules := DefaultRules()
	rules.MinHeaderLength = 10
	validator := NewValidator(rules)

	tests := []struct {
		name       string
		input      string
		shouldPass bool
	}{
		{
			name:       "valid minimum length",
			input:      "feat(a): implement login",
			shouldPass: true,
		},
		{
			name:       "below minimum length",
			input:      "feat: add",
			shouldPass: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isValid := validator.Validate(tt.input)
			if isValid != tt.shouldPass {
				t.Errorf("Expected shouldPass=%v, but got isValid=%v", tt.shouldPass, isValid)
			}
		})
	}
}

func TestValidateCommitType(t *testing.T) {
	validator := NewValidator(DefaultRules())

	tests := []struct {
		name       string
		input      string
		shouldPass bool
	}{
		{"feat type", "feat: add new feature", true},
		{"fix type", "fix: resolve bug", true},
		{"docs type", "docs: update readme", true},
		{"style type", "style: format code", true},
		{"refactor type", "refactor: restructure auth", true},
		{"perf type", "perf: optimize queries", true},
		{"test type", "test: add unit tests", true},
		{"chore type", "chore: update dependencies", true},
		{"ci type", "ci: add github actions", true},
		{"build type", "build: update makefile", true},
		{"revert type", "revert: undo previous change", true},
		{"invalid type", "invalid: add feature", false},
		{"uppercase type", "Feat: add feature", false},
		{"abbreviated type", "f: add feature", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isValid := validator.Validate(tt.input)
			if isValid != tt.shouldPass {
				t.Errorf("Expected shouldPass=%v, but got isValid=%v", tt.shouldPass, isValid)
				if !isValid {
					t.Logf("Errors: %s", validator.ErrorsAsString())
				}
			}
		})
	}
}

func TestValidateScope(t *testing.T) {
	tests := []struct {
		name         string
		input        string
		requireScope bool
		shouldPass   bool
	}{
		{
			name:         "scope not required, scope provided",
			input:        "feat(auth): add login",
			requireScope: false,
			shouldPass:   true,
		},
		{
			name:         "scope not required, scope missing",
			input:        "feat: add login",
			requireScope: false,
			shouldPass:   true,
		},
		{
			name:         "scope required, scope provided",
			input:        "feat(auth): add login",
			requireScope: true,
			shouldPass:   true,
		},
		{
			name:         "scope required, scope missing",
			input:        "feat: add login",
			requireScope: true,
			shouldPass:   false,
		},
		{
			name:         "scope with hyphen",
			input:        "feat(core-api): add login",
			requireScope: false,
			shouldPass:   true,
		},
		{
			name:         "scope with underscore",
			input:        "feat(auth_service): add login",
			requireScope: false,
			shouldPass:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rules := DefaultRules()
			rules.RequireScope = tt.requireScope
			validator := NewValidator(rules)

			isValid := validator.Validate(tt.input)
			if isValid != tt.shouldPass {
				t.Errorf("Expected shouldPass=%v, but got isValid=%v", tt.shouldPass, isValid)
			}
		})
	}
}

func TestValidateDescription(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		requireDesc bool
		shouldPass  bool
	}{
		{
			name:        "valid description",
			input:       "feat: add login feature",
			requireDesc: true,
			shouldPass:  true,
		},
		{
			name:        "missing description",
			input:       "feat:",
			requireDesc: true,
			shouldPass:  false,
		},
		{
			name:        "description not required, missing",
			input:       "feat:",
			requireDesc: false,
			shouldPass:  false, // because parse will fail
		},
		{
			name:        "description starting with uppercase",
			input:       "feat: Add login feature",
			requireDesc: true,
			shouldPass:  false,
		},
		{
			name:        "description with numbers",
			input:       "feat: add 2fa authentication",
			requireDesc: true,
			shouldPass:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rules := DefaultRules()
			rules.RequireDescription = tt.requireDesc
			validator := NewValidator(rules)

			isValid := validator.Validate(tt.input)
			if isValid != tt.shouldPass {
				t.Errorf("Expected shouldPass=%v, but got isValid=%v", tt.shouldPass, isValid)
			}
		})
	}
}

// ===== Body Length Tests =====

func TestValidateBodyLineLength(t *testing.T) {
	rules := DefaultRules()
	rules.MaxBodyLineLength = 50
	validator := NewValidator(rules)

	tests := []struct {
		name       string
		input      string
		shouldPass bool
	}{
		{
			name: "short body lines",
			input: `feat: add feature
This is a short body line that is acceptable.
Another short line here.`,
			shouldPass: true,
		},
		{
			name: "body line exceeds max length",
			input: `feat: add feature
This is a very long body line that exceeds the maximum allowed character count and should fail validation.`,
			shouldPass: false,
		},
		{
			name: "mixed line lengths",
			input: `feat: add feature
Short line.
This is a very long body line that exceeds the maximum allowed character count and should fail validation.`,
			shouldPass: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isValid := validator.Validate(tt.input)
			if isValid != tt.shouldPass {
				t.Errorf("Expected shouldPass=%v, but got isValid=%v", tt.shouldPass, isValid)
			}
		})
	}
}

// ===== Imperative Mood Tests =====

func TestValidateImperativeMood(t *testing.T) {
	validator := NewValidator(DefaultRules())

	tests := []struct {
		name       string
		input      string
		shouldPass bool
	}{
		{"imperative: add", "feat: add new feature", true},
		{"imperative: implement", "feat: implement authentication", true},
		{"imperative: refactor", "refactor: refactor database layer", true},
		{"past tense: added", "feat: added new feature", false},
		{"past tense: fixed", "fix: fixed null pointer bug", false},
		{"past tense: changed", "feat: changed the behavior", false},
		{"past tense: removed", "feat: removed legacy code", false},
		{"past tense: updated", "chore: updated dependencies", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isValid := validator.Validate(tt.input)
			if isValid != tt.shouldPass {
				t.Errorf("Expected shouldPass=%v, but got isValid=%v", tt.shouldPass, isValid)
			}
		})
	}
}

// ===== Integration Tests =====

func TestValidateComplexCommit(t *testing.T) {
	input := `feat(auth): implement oauth2 authentication

This commit adds OAuth2 support to the authentication module.

The implementation includes:
- Provider integration (Google, GitHub)
- Token refresh mechanism
- Secure state management

Closes: #123
Co-authored-by: John Doe <john@example.com>`

	validator := NewValidator(DefaultRules())
	isValid := validator.Validate(input)
	if !isValid {
		t.Errorf("Valid complex commit failed validation: %s", validator.ErrorsAsString())
	}
}

func TestValidateCommitWithFooters(t *testing.T) {
	input := `fix(database): resolve connection pool deadlock

Fixed an issue where database connections would deadlock under high load.

Reviewed-by: Jane Smith <jane@example.com>
Closes: #456`

	validator := NewValidator(DefaultRules())
	isValid := validator.Validate(input)
	if !isValid {
		t.Errorf("Valid commit with footers failed validation: %s", validator.ErrorsAsString())
	}
}

// ===== Configuration Tests =====

func TestDefaultRulesInitialization(t *testing.T) {
	rules := DefaultRules()

	if rules.MaxHeaderLength != 100 {
		t.Errorf("MaxHeaderLength mismatch: expected 100, got %d", rules.MaxHeaderLength)
	}
	if rules.MinHeaderLength != 5 {
		t.Errorf("MinHeaderLength mismatch: expected 5, got %d", rules.MinHeaderLength)
	}
	if rules.MaxBodyLineLength != 100 {
		t.Errorf("MaxBodyLineLength mismatch: expected 100, got %d", rules.MaxBodyLineLength)
	}
	if !rules.RequireDescription {
		t.Errorf("RequireDescription should be true")
	}
	if rules.RequireScope {
		t.Errorf("RequireScope should be false")
	}

	expectedTypes := 11 // feat, fix, docs, style, refactor, perf, test, chore, ci, build, revert
	if len(rules.AllowedTypes) != expectedTypes {
		t.Errorf("AllowedTypes count mismatch: expected %d, got %d", expectedTypes, len(rules.AllowedTypes))
	}
}

func TestCustomRulesValidation(t *testing.T) {
	customRules := &CommitRule{
		MaxHeaderLength:    80,
		MaxBodyLineLength:  80,
		MinHeaderLength:    8,
		AllowedTypes:       []string{"feature", "bugfix"},
		RequireScope:       true,
		RequireDescription: true,
	}

	validator := NewValidator(customRules)

	// Should fail with default types
	isValid := validator.Validate("feat: add feature")
	if isValid {
		t.Errorf("Should fail with non-custom type 'feat'")
	}

	// Should pass with custom types
	isValid = validator.Validate("feature(auth): add feature")
	if !isValid {
		t.Errorf("Should pass with custom type 'feature': %s", validator.ErrorsAsString())
	}
}

// ===== Error Reporting Tests =====

func TestErrorsAsString(t *testing.T) {
	validator := NewValidator(DefaultRules())
	validator.Validate("invalid commit")

	errorString := validator.ErrorsAsString()
	if !strings.Contains(errorString, "Commit validation failed") {
		t.Errorf("Error string should contain 'Commit validation failed'")
	}
	if !strings.Contains(errorString, "[E") {
		t.Errorf("Error string should contain error codes")
	}
	if !strings.Contains(errorString, "Line") {
		t.Errorf("Error string should contain line numbers")
	}
}

func TestMultipleValidationErrors(t *testing.T) {
	rules := DefaultRules()
	rules.RequireScope = true
	rules.MaxHeaderLength = 30
	validator := NewValidator(rules)

	// This commit has multiple errors:
	// 1. Missing scope
	// 2. Exceeds header length
	// 3. Invalid type
	validator.Validate("invalid: add some feature with very long description")

	errors := validator.Errors()
	if len(errors) == 0 {
		t.Errorf("Should have validation errors")
	}

	// Verify error codes are present
	errorCodes := make(map[string]bool)
	for _, err := range errors {
		errorCodes[err.Code] = true
	}

	if !errorCodes["E001"] && !errorCodes["E002"] && !errorCodes["E004"] {
		t.Errorf("Expected multiple error codes, got: %v", errorCodes)
	}
}

// ===== Edge Cases =====

func TestEdgeCasesCommitMessages(t *testing.T) {
	validator := NewValidator(DefaultRules())

	tests := []struct {
		name       string
		input      string
		shouldPass bool
	}{
		{
			name:       "special chars in scope",
			input:      "feat(api-v2): add endpoint",
			shouldPass: true,
		},
		{
			name:       "numbers in description",
			input:      "feat: add http2 support",
			shouldPass: true,
		},
		{
			name:       "emoji in description",
			input:      "feat: add feature 🎉",
			shouldPass: true,
		},
		{
			name: "url in body",
			input: `feat: add docs link

See: https://example.com/docs for more info.`,
			shouldPass: true,
		},
		{
			name: "multiline with blank lines",
			input: `feat: add feature

Implementation details here.

More details after blank line.`,
			shouldPass: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isValid := validator.Validate(tt.input)
			if isValid != tt.shouldPass {
				t.Errorf("Expected shouldPass=%v, but got isValid=%v", tt.shouldPass, isValid)
				if !isValid {
					t.Logf("Errors: %s", validator.ErrorsAsString())
				}
			}
		})
	}
}

func BenchmarkValidation(b *testing.B) {
	validator := NewValidator(DefaultRules())
	commit := "feat(performance): optimize database query execution"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		validator.Validate(commit)
	}
}

func BenchmarkParse(b *testing.B) {
	validator := NewValidator(DefaultRules())
	commit := "feat(performance): optimize database query execution"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		validator.Parse(commit)
	}
}
