// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// This file reads kinds of values the platform's part of the configuration has too, so that
// both hold them to the same rules. Every error wraps ErrInvalidConfig.

// ReadSecret reads a secret from the file that the variable setting+"_FILE" names (a
// regular one neither group nor others can read; preferred) or from the variable setting,
// which it then takes out of the environment. Both at once are refused. The secret is ""
// with neither, and also for an empty file: whoever needs it tells the two apart.
func ReadSecret(e Env, setting string) (platform.Secret, error) {
	fileSetting := setting + "_FILE"
	value, file := e.Getenv(setting), e.Getenv(fileSetting)
	switch {
	case value != "" && file != "":
		return "", invalid("set %s or %s, not both", setting, fileSetting)
	case file != "":
		return secretFile(e, fileSetting, file)
	case value != "":
		if err := e.Unsetenv(setting); err != nil {
			return "", invalid("cannot remove %s from the environment: %w", setting, err)
		}
	}
	return platform.Secret(value), nil
}

// secretFile reads a secret from a regular file that neither group nor others can read or
// replace the content of;
// option names the variable that pointed to it.
func secretFile(e Env, option, file string) (platform.Secret, error) {
	info, err := e.Stat(file)
	if err != nil {
		return "", invalid("%s: %w", option, err)
	}
	if !info.Mode().IsRegular() {
		return "", invalid("%s is not a regular file", option)
	}
	if info.Mode().Perm()&0o044 != 0 {
		return "", invalid("%s is readable by group or others; make it readable by its owner only (chmod 600)", option)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", invalid("%s is writable by group or others; make it writable by its owner only (chmod 600)", option)
	}
	data, err := e.ReadFile(file)
	if err != nil {
		return "", invalid("%s: %w", option, err)
	}
	return platform.Secret(strings.TrimSpace(string(data))), nil
}

// ParseProxy reads the one IP address of a proxy that setting holds: no range, list, host
// name, zone, unspecified or multicast address.
func ParseProxy(setting, value string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(value)
	if err == nil {
		ip = ip.Unmap() // IsUnspecified does not look into ::ffff:0.0.0.0
	}
	if err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
		return netip.Addr{}, invalid("%s must be one IP address", setting)
	}
	return ip, nil
}

// ParseOrigin reads an absolute http(s) URL that names an origin only: no user info, path,
// query or fragment. what is the URL's name in the error.
func ParseOrigin(what, value string) (*url.URL, error) {
	u, err := origin(value)
	if err != nil {
		return nil, invalid("%s: %w", what, err)
	}
	return u, nil
}

// origin parses an absolute http(s) URL that names an origin only: no user info, path,
// query or fragment.
func origin(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, errors.New("scheme must be http or https")
	case u.Host == "" || u.Opaque != "":
		return nil, errors.New("host missing")
	case u.User != nil:
		return nil, errors.New("user info not allowed")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(s, "#"):
		return nil, errors.New("query or fragment not allowed")
	case u.Path != "" && u.Path != "/":
		return nil, errors.New("path not allowed")
	}
	return &url.URL{Scheme: u.Scheme, Host: strings.ToLower(u.Host)}, nil
}
