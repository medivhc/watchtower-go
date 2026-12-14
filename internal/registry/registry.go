package registry

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

type Service struct {
	Name       string
	BaseURL    string
	HealthPath string
}

func Load(path string) ([]Service, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Parse(f)
}

func Parse(r interface{ Read([]byte) (int, error) }) ([]Service, error) {
	sc := bufio.NewScanner(r)
	var out []Service
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := row(line)
		if len(cells) < 2 || isSep(cells) || strings.EqualFold(cells[0], "service") || strings.EqualFold(cells[0], "name") {
			continue
		}
		base := strings.TrimRight(cells[1], "/")
		u, err := url.Parse(base)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			continue
		}
		health := "/healthz"
		if len(cells) > 2 && cells[2] != "" {
			health = cells[2]
			if !strings.HasPrefix(health, "/") {
				health = "/" + health
			}
		}
		out = append(out, Service{Name: cells[0], BaseURL: base, HealthPath: health})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("registry: no services")
	}
	return out, nil
}

func row(line string) []string {
	line = strings.Trim(line, "|")
	parts := strings.Split(line, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func isSep(cells []string) bool {
	for _, c := range cells {
		if c == "" {
			continue
		}
		if strings.Trim(c, "-: ") != "" {
			return false
		}
	}
	return true
}

func (s Service) Validate() error {
	u, err := url.Parse(s.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid base_url %q", s.BaseURL)
	}
	if strings.TrimSpace(s.Name) == "" {
		return errors.New("empty service name")
	}
	return nil
}
