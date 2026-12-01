package config

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// movedToUI are prefixes of variables for settings that are now edited in the
// web UI only.
var movedToUI = []string{EnvPrefix + "ENABLE_BANKING_APPS", EnvPrefix + "WEALTHFOLIO_PROFILE_PASSWORDS"}

// applyEnv sets config values from WFEB_* environment variables and records
// them in cfg.Locked. The variable name is the upper-cased key path joined
// with "_", e.g. sync.pending.match_window_days → WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS.
// Lists are comma-separated.
func applyEnv(cfg *Config, environ []string) error {
	env := map[string]string{}
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.HasPrefix(k, EnvPrefix) {
			env[k] = v
		}
	}
	if _, ok := env[EnvPrefix+"CONFIG"]; ok {
		return fmt.Errorf("%sCONFIG is set, but configuration files are no longer read: "+
			"set WFEB_* environment variables instead and edit the other settings in the web UI (see README)", EnvPrefix)
	}
	cfg.Locked = map[string]string{}
	if len(env) == 0 {
		return nil
	}
	known := map[string]bool{}
	if err := walkEnv(reflect.ValueOf(cfg).Elem(), strings.TrimSuffix(EnvPrefix, "_"), "", env, known, cfg.Locked); err != nil {
		return err
	}
	for k := range env {
		if known[k] {
			continue
		}
		for _, p := range movedToUI {
			if strings.HasPrefix(k, p) {
				return fmt.Errorf("%s is no longer read: this is set in the web UI now (Settings)", k)
			}
		}
		return fmt.Errorf("unknown environment variable %s (no matching config key)", k)
	}
	return nil
}

var durationType = reflect.TypeFor[time.Duration]()

func walkEnv(v reflect.Value, prefix, pathPrefix string, env map[string]string, known map[string]bool, locked map[string]string) error {
	t := v.Type()
	for i := range t.NumField() {
		field := t.Field(i)
		tag, _, _ := strings.Cut(field.Tag.Get("env"), ",")
		if tag == "" || tag == "-" {
			continue
		}
		name := prefix + "_" + strings.ToUpper(tag)
		path := pathPrefix + tag
		fv := v.Field(i)
		if field.Type.Kind() == reflect.Struct && field.Type != durationType {
			if err := walkEnv(fv, name, path+".", env, known, locked); err != nil {
				return err
			}
			continue
		}
		raw, ok := env[name]
		if !ok {
			continue
		}
		if err := setScalar(fv, raw); err != nil {
			if err == errUnsupported {
				continue // not settable from env; reported as unknown
			}
			return fmt.Errorf("%s: %w", name, err)
		}
		known[name] = true
		locked[path] = name
	}
	return nil
}

var errUnsupported = fmt.Errorf("unsupported type")

func setScalar(fv reflect.Value, raw string) error {
	switch {
	case fv.Type() == durationType:
		d, err := time.ParseDuration(raw)
		if err != nil {
			return err
		}
		fv.SetInt(int64(d))
		return nil
	case fv.Kind() == reflect.String:
		fv.SetString(raw)
		return nil
	case fv.Kind() == reflect.Int:
		n, err := strconv.Atoi(raw)
		if err != nil {
			return fmt.Errorf("not an integer: %q", raw)
		}
		fv.SetInt(int64(n))
		return nil
	case fv.Kind() == reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return fmt.Errorf("not a boolean: %q", raw)
		}
		fv.SetBool(b)
		return nil
	case fv.Kind() == reflect.Slice:
		var parts []string
		if strings.TrimSpace(raw) != "" {
			for p := range strings.SplitSeq(raw, ",") {
				parts = append(parts, strings.TrimSpace(p))
			}
		}
		out := reflect.MakeSlice(fv.Type(), len(parts), len(parts))
		for i, p := range parts {
			switch fv.Type().Elem().Kind() {
			case reflect.String, reflect.Int:
				if err := setScalar(out.Index(i), p); err != nil {
					return err
				}
			default:
				return errUnsupported
			}
		}
		fv.Set(out)
		return nil
	default:
		return errUnsupported
	}
}
