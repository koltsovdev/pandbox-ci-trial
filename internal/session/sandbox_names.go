package session

import (
	"errors"
	"slices"
	"strconv"
)

const (
	DefaultNameSet = "space"
	// nameChoices is how many of the best known free names a new sandbox can
	// get.
	nameChoices  = 5
	exampleNames = 3 // shown for each set in Settings
)

var (
	ErrUnknownNameSet      = errors.New("unknown sandbox name set")
	ErrNameSettingConflict = errors.New("sandbox names revision conflict")
)

// NameSetting is the set the owner chose for new sandboxes. Revision 0: none
// was ever saved.
type NameSetting struct {
	Set      string `bson:"set" json:"set"`
	Revision int64  `bson:"revision" json:"revision"`
}

// NameSet is one list new sandboxes take their names from, best known first.
type NameSet struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Examples []string `json:"examples"`
	names    []string
}

// nameSets holds single lowercase words: a name is also the sandbox's address
// in the messenger. Names of agent models are left out.
var nameSets = []NameSet{
	{Key: "space", Label: "Space", names: []string{
		"mars", "jupiter", "saturn", "venus", "mercury", "neptune", "pluto", "orion",
		"andromeda", "sirius", "polaris", "vega", "europa", "phoenix", "pegasus", "apollo",
		"halley", "hercules", "perseus", "atlas", "pandora", "io", "callisto", "ganymede",
		"triton", "centauri", "cassiopeia", "altair", "antares", "rigel", "castor", "pollux",
		"draco", "lyra", "hydra", "cygnus", "aquila", "leo", "aries", "taurus",
		"aquarius", "ceres", "vesta", "juno", "phobos", "calypso", "oberon", "ariel",
		"miranda",
	}},
	{Key: "nato", Label: "NATO alphabet", names: []string{
		"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel",
		"india", "juliet", "kilo", "lima", "mike", "november", "oscar", "papa",
		"quebec", "romeo", "sierra", "tango", "uniform", "victor", "whiskey", "xray",
		"yankee", "zulu",
	}},
	{Key: "fruits", Label: "Fruits", names: []string{
		"apple", "banana", "orange", "strawberry", "lemon", "grape", "watermelon", "pineapple",
		"mango", "cherry", "peach", "pear", "blueberry", "raspberry", "kiwi", "lime",
		"coconut", "avocado", "plum", "melon", "apricot", "blackberry", "grapefruit", "pomegranate",
		"papaya", "fig", "cranberry", "tangerine", "mandarin", "nectarine", "guava", "lychee",
		"olive", "persimmon", "passionfruit", "dragonfruit", "cantaloupe", "currant", "gooseberry", "mulberry",
		"clementine", "quince", "kumquat", "starfruit", "durian", "pomelo", "plantain", "elderberry",
		"jackfruit", "yuzu",
	}},
	{Key: "animals", Label: "Animals", names: []string{
		"lion", "tiger", "elephant", "bear", "wolf", "fox", "panda", "dolphin",
		"eagle", "monkey", "giraffe", "zebra", "rabbit", "penguin", "koala", "kangaroo",
		"leopard", "cheetah", "owl", "shark", "whale", "turtle", "crocodile", "gorilla",
		"deer", "camel", "hippo", "rhino", "swan", "parrot", "octopus", "otter",
		"beaver", "hedgehog", "raccoon", "moose", "bison", "jaguar", "panther", "lynx",
		"badger", "buffalo", "flamingo", "peacock", "seal", "walrus", "lemur", "hawk",
		"puma", "goose",
	}},
	{Key: "cities", Label: "Cities", names: []string{
		"paris", "london", "tokyo", "rome", "dubai", "barcelona", "sydney", "berlin",
		"madrid", "amsterdam", "singapore", "istanbul", "venice", "chicago", "miami", "boston",
		"vienna", "prague", "lisbon", "milan", "athens", "toronto", "seoul", "bangkok",
		"cairo", "florence", "dublin", "brussels", "munich", "stockholm", "copenhagen", "oslo",
		"helsinki", "budapest", "warsaw", "zurich", "geneva", "vancouver", "melbourne", "seattle",
		"denver", "dallas", "houston", "montreal", "lima", "havana", "kyoto", "osaka",
		"naples", "nice",
	}},
}

// NameSets are the sets the owner can choose from, the default first.
func NameSets() []NameSet {
	sets := slices.Clone(nameSets)
	for index := range sets {
		sets[index].Examples = slices.Clone(sets[index].names[:exampleNames])
	}
	return sets
}

func KnownNameSet(key string) bool {
	return slices.ContainsFunc(nameSets, func(set NameSet) bool { return set.Key == key })
}

// freeName picks one of the best known free names of a set. Only when every
// name is taken does the set repeat with a number: mars2, jupiter2.
func freeName(key string, used map[string]bool, pick func(int) int) string {
	set := nameSets[max(0, slices.IndexFunc(nameSets, func(set NameSet) bool { return set.Key == key }))]
	for round := 1; ; round++ {
		free := []string{}
		for _, name := range set.names {
			if round > 1 {
				name += strconv.Itoa(round)
			}
			if !used[name] && len(free) < nameChoices {
				free = append(free, name)
			}
		}
		if len(free) > 0 {
			return free[pick(len(free))]
		}
	}
}
