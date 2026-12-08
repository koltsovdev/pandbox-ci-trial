package session

import (
	"errors"
	"fmt"
	"math"
)

const (
	SandboxLimit          = 32
	DisplayPaletteVersion = 1
)

var ErrDisplayIdentityContention = errors.New("sandbox display identity contention")

type SandboxLimitError struct {
	Limit int
}

func (e *SandboxLimitError) Error() string {
	return fmt.Sprintf("sandbox limit reached: %d", e.Limit)
}

type DisplayIdentity struct {
	Name           string `bson:"name" json:"name"`
	ColorKey       string `bson:"color_key" json:"color_key"`
	PaletteVersion int    `bson:"palette_version" json:"palette_version"`
	Background     string `bson:"-" json:"background"`
	Foreground     string `bson:"-" json:"foreground"`
}

type displayColor struct {
	Key string
	Hex string
	RGB [3]int
}

var displayNames = []string{
	"io", "europa", "ganymede", "callisto", "amalthea", "thebe", "adrastea", "metis",
	"himalia", "elara", "lysithea", "leda", "ananke", "carme", "pasiphae", "sinope",
	"titan", "rhea", "iapetus", "dione", "tethys", "enceladus", "mimas", "hyperion",
	"phoebe", "janus", "epimetheus", "atlas", "prometheus", "pandora", "pan", "triton",
	"nereid", "proteus", "larissa", "galatea", "despina", "naiad", "ceres", "vesta",
}

// displayColors is a checked-in Glasbey categorical palette generated for a
// dark UI. The stable key, not the array position or hex value, is persisted.
var displayColors = []displayColor{
	{Key: "g01", Hex: "#d60000", RGB: [3]int{214, 0, 0}}, {Key: "g02", Hex: "#018700", RGB: [3]int{1, 135, 0}},
	{Key: "g03", Hex: "#b500ff", RGB: [3]int{181, 0, 255}}, {Key: "g04", Hex: "#05acc6", RGB: [3]int{5, 172, 198}},
	{Key: "g05", Hex: "#97ff00", RGB: [3]int{151, 255, 0}}, {Key: "g06", Hex: "#ffa52f", RGB: [3]int{255, 165, 47}},
	{Key: "g07", Hex: "#ff8ec8", RGB: [3]int{255, 142, 200}}, {Key: "g08", Hex: "#79525e", RGB: [3]int{121, 82, 94}},
	{Key: "g09", Hex: "#00fdcf", RGB: [3]int{0, 253, 207}}, {Key: "g10", Hex: "#afa5ff", RGB: [3]int{175, 165, 255}},
	{Key: "g11", Hex: "#93ac83", RGB: [3]int{147, 172, 131}}, {Key: "g12", Hex: "#9a6900", RGB: [3]int{154, 105, 0}},
	{Key: "g13", Hex: "#366962", RGB: [3]int{54, 105, 98}}, {Key: "g14", Hex: "#d3008c", RGB: [3]int{211, 0, 140}},
	{Key: "g15", Hex: "#fdf490", RGB: [3]int{253, 244, 144}}, {Key: "g16", Hex: "#c86e66", RGB: [3]int{200, 110, 102}},
	{Key: "g17", Hex: "#9ee2ff", RGB: [3]int{158, 226, 255}}, {Key: "g18", Hex: "#00c846", RGB: [3]int{0, 200, 70}},
	{Key: "g19", Hex: "#805cbb", RGB: [3]int{128, 92, 187}}, {Key: "g20", Hex: "#c0b9b3", RGB: [3]int{192, 185, 179}},
	{Key: "g21", Hex: "#a92a2e", RGB: [3]int{169, 42, 46}}, {Key: "g22", Hex: "#3090e4", RGB: [3]int{48, 144, 228}},
	{Key: "g23", Hex: "#ff4a46", RGB: [3]int{255, 74, 70}}, {Key: "g24", Hex: "#6771cb", RGB: [3]int{103, 113, 203}},
	{Key: "g25", Hex: "#ff00f4", RGB: [3]int{255, 0, 244}}, {Key: "g26", Hex: "#1b4400", RGB: [3]int{27, 68, 0}},
	{Key: "g27", Hex: "#4d2b00", RGB: [3]int{77, 43, 0}}, {Key: "g28", Hex: "#00ac8b", RGB: [3]int{0, 172, 139}},
	{Key: "g29", Hex: "#b3db00", RGB: [3]int{179, 219, 0}}, {Key: "g30", Hex: "#7c0034", RGB: [3]int{124, 0, 52}},
	{Key: "g31", Hex: "#728572", RGB: [3]int{114, 133, 114}}, {Key: "g32", Hex: "#ff7ed1", RGB: [3]int{255, 126, 209}},
	{Key: "g33", Hex: "#85f4b3", RGB: [3]int{133, 244, 179}}, {Key: "g34", Hex: "#583d6f", RGB: [3]int{88, 61, 111}},
	{Key: "g35", Hex: "#ad6bff", RGB: [3]int{173, 107, 255}}, {Key: "g36", Hex: "#00d5ff", RGB: [3]int{0, 213, 255}},
	{Key: "g37", Hex: "#ffcd00", RGB: [3]int{255, 205, 0}}, {Key: "g38", Hex: "#008f96", RGB: [3]int{0, 143, 150}},
	{Key: "g39", Hex: "#ff705a", RGB: [3]int{255, 112, 90}}, {Key: "g40", Hex: "#6bbbff", RGB: [3]int{107, 187, 255}},
}

func DisplayNames() []string { return append([]string(nil), displayNames...) }

func DisplayPalette() []DisplayIdentity {
	result := make([]DisplayIdentity, 0, len(displayColors))
	for _, color := range displayColors {
		result = append(result, resolvedDisplayIdentity(DisplayIdentity{
			ColorKey: color.Key, PaletteVersion: DisplayPaletteVersion,
		}))
	}
	return result
}

func ResolveDisplayIdentity(value DisplayIdentity) (DisplayIdentity, bool) {
	if value.PaletteVersion != DisplayPaletteVersion {
		return DisplayIdentity{}, false
	}
	for _, color := range displayColors {
		if color.Key == value.ColorKey {
			return resolvedDisplayIdentity(value), true
		}
	}
	return DisplayIdentity{}, false
}

func AssignDisplayIdentity(occupied []DisplayIdentity, occupiedSlots map[int]bool) (DisplayIdentity, int, error) {
	if len(occupiedSlots) >= SandboxLimit {
		return DisplayIdentity{}, 0, &SandboxLimitError{Limit: SandboxLimit}
	}
	usedNames := make(map[string]bool, len(occupied))
	usedColors := make(map[string]bool, len(occupied))
	for _, value := range occupied {
		usedNames[value.Name] = true
		usedColors[value.ColorKey] = true
	}
	name := ""
	for _, candidate := range displayNames {
		if !usedNames[candidate] {
			name = candidate
			break
		}
	}
	if name == "" {
		return DisplayIdentity{}, 0, ErrDisplayIdentityContention
	}
	slot := 0
	for occupiedSlots[slot] {
		slot++
	}
	color := selectDisplayColor(occupied, usedColors)
	if color == nil {
		return DisplayIdentity{}, 0, ErrDisplayIdentityContention
	}
	return resolvedDisplayIdentity(DisplayIdentity{
		Name: name, ColorKey: color.Key, PaletteVersion: DisplayPaletteVersion,
	}), slot, nil
}

func resolvedDisplayIdentity(value DisplayIdentity) DisplayIdentity {
	for _, color := range displayColors {
		if color.Key != value.ColorKey {
			continue
		}
		value.Background = color.Hex
		value.Foreground = bestForeground(color.RGB)
		return value
	}
	return value
}

func selectDisplayColor(occupied []DisplayIdentity, used map[string]bool) *displayColor {
	var selected *displayColor
	best := -1
	for index := range displayColors {
		candidate := &displayColors[index]
		if used[candidate.Key] {
			continue
		}
		minimum := int(^uint(0) >> 1)
		if len(occupied) == 0 {
			minimum = int(^uint(0) >> 1)
		}
		for _, value := range occupied {
			other := colorByKey(value.ColorKey)
			if other == nil {
				continue
			}
			distance := colorDistance(candidate.RGB, other.RGB)
			if distance < minimum {
				minimum = distance
			}
		}
		if selected == nil || minimum > best {
			selected, best = candidate, minimum
		}
	}
	return selected
}

func colorByKey(key string) *displayColor {
	for index := range displayColors {
		if displayColors[index].Key == key {
			return &displayColors[index]
		}
	}
	return nil
}

func colorDistance(a, b [3]int) int {
	// Glasbey maximizes perceptual, not encoded RGB, separation. Delta E 76
	// is deterministic for this fixed catalog and avoids an order-dependent
	// browser implementation. Scale before rounding so stable ties retain the
	// checked-in palette order.
	left, right := rgbToLab(a), rgbToLab(b)
	dl, da, db := left[0]-right[0], left[1]-right[1], left[2]-right[2]
	return int(math.Round((dl*dl + da*da + db*db) * 1000))
}

func rgbToLab(rgb [3]int) [3]float64 {
	linear := [3]float64{}
	for index, value := range rgb {
		channel := float64(value) / 255
		if channel <= 0.04045 {
			linear[index] = channel / 12.92
		} else {
			linear[index] = math.Pow((channel+0.055)/1.055, 2.4)
		}
	}
	x := (0.4124564*linear[0] + 0.3575761*linear[1] + 0.1804375*linear[2]) / 0.95047
	y := 0.2126729*linear[0] + 0.7151522*linear[1] + 0.0721750*linear[2]
	z := (0.0193339*linear[0] + 0.1191920*linear[1] + 0.9503041*linear[2]) / 1.08883
	f := func(value float64) float64 {
		if value > 216.0/24389.0 {
			return math.Cbrt(value)
		}
		return (24389.0/27.0*value + 16) / 116
	}
	fx, fy, fz := f(x), f(y), f(z)
	return [3]float64{116*fy - 16, 500 * (fx - fy), 200 * (fy - fz)}
}

func bestForeground(rgb [3]int) string {
	luminance := relativeLuminance(rgb)
	blackContrast := (luminance + 0.05) / 0.05
	whiteContrast := 1.05 / (luminance + 0.05)
	if blackContrast >= whiteContrast {
		return "#000000"
	}
	return "#ffffff"
}

func relativeLuminance(rgb [3]int) float64 {
	channel := func(value int) float64 {
		parsed := float64(value) / 255
		if parsed <= 0.04045 {
			return parsed / 12.92
		}
		return math.Pow((parsed+0.055)/1.055, 2.4)
	}
	return 0.2126*channel(rgb[0]) + 0.7152*channel(rgb[1]) + 0.0722*channel(rgb[2])
}
