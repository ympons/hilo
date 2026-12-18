package chart

import "github.com/mitchellh/copystructure"

func copyValues(v map[string]any) (map[string]any, error) {
	c, err := copystructure.Copy(v)
	if err != nil {
		return nil, err
	}
	m, _ := c.(map[string]any)
	return m, nil
}

// coalesce merges user values over defaults the way Helm 3 did: user
// values win, a user null removes the key, tables merge, and nulls in the
// defaults are kept.
func coalesce(user, defaults map[string]any) map[string]any {
	if defaults == nil {
		defaults = map[string]any{}
	}
	for k, uv := range user {
		dv, ok := defaults[k]
		switch {
		case uv == nil:
			delete(defaults, k)
		case ok && istable(uv) && istable(dv):
			defaults[k] = coalesce(uv.(map[string]any), dv.(map[string]any))
		default:
			defaults[k] = uv
		}
	}
	return defaults
}

func istable(v any) bool {
	_, ok := v.(map[string]any)
	return ok
}
