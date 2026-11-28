package config

import (
	"fmt"
	"reflect"
	"strings"
)

// tomlName is the key a struct field decodes from: its toml tag, else its
// name lowercased (the decoder matches an untagged field case-insensitively).
// "" for a field the file never sets.
func tomlName(f reflect.StructField) string {
	tag, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
	switch tag {
	case "-":
		return ""
	case "":
		return strings.ToLower(f.Name)
	}
	return tag
}

// KnownRepoKey reports whether a repos.toml row has key.
func KnownRepoKey(key string) bool {
	t := reflect.TypeOf(Repo{})
	for i := 0; i < t.NumField(); i++ {
		if tomlName(t.Field(i)) == key {
			return true
		}
	}
	return false
}

// SetRepoKey sets key on r to value (a list comma-separated).
func SetRepoKey(r *Repo, key, value string) error {
	v := reflect.ValueOf(r).Elem()
	for i := 0; i < v.NumField(); i++ {
		if tomlName(v.Type().Field(i)) != key || key == "" {
			continue
		}
		f := v.Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString(value)
		case reflect.Slice:
			var l []string
			for _, s := range strings.Split(value, ",") {
				if s = strings.TrimSpace(s); s != "" {
					l = append(l, s)
				}
			}
			f.Set(reflect.ValueOf(l))
		default:
			return fmt.Errorf("repos.toml %s: can't set a %s", key, f.Kind())
		}
		return r.check()
	}
	return fmt.Errorf("%s is not a key of a repos.toml row", key)
}
