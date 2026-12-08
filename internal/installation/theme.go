package installation

import "errors"

type Theme string

const (
	DarkTheme  Theme = "dark"
	LightTheme Theme = "light"
)

type SandboxNameStyle string

const (
	SandboxNameBadge SandboxNameStyle = "badge"
	SandboxNameText  SandboxNameStyle = "text"
)

func (style SandboxNameStyle) Valid() bool {
	return style == SandboxNameBadge || style == SandboxNameText
}

var (
	ErrInvalidTheme            = errors.New("invalid owner theme")
	ErrInvalidSandboxNameStyle = errors.New("invalid sandbox name style")
	ErrThemeConflict           = errors.New("theme revision conflict")
)

type ThemeSettings struct {
	Theme            Theme            `json:"theme" bson:"theme"`
	Revision         int64            `json:"revision" bson:"revision"`
	SandboxNameStyle SandboxNameStyle `json:"sandbox_name_style,omitempty" bson:"sandbox_name_style,omitempty"`
}

func (theme Theme) Valid() bool {
	return theme == DarkTheme || theme == LightTheme
}
