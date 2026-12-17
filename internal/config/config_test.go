package config

import (
	"os"
	"path/filepath"
	"testing"
)

func valid() Config {
	return Config{Port: "5000", ServerName: "backend.example.test", FrontendPublicURL: "https://stud.test:8443", BasePath: "/",
		DBHost: "db.test", DBPort: "5432", DBName: "stud", DBUser: "stud_app", S3Endpoint: "s3.test:8333", ImageBucket: "images", VideoBucket: "videos", DocumentBucket: "documents"}
}
func TestValidate(t *testing.T) {
	if err := valid().Validate(); err != nil {
		t.Fatal(err)
	}
	for label, bad := range map[string]func(*Config){
		"plaintext":   func(c *Config) { c.FrontendPublicURL = "http://stud.test" },
		"wildcard":    func(c *Config) { c.FrontendPublicURL = "https://*.test" },
		"credentials": func(c *Config) { c.FrontendPublicURL = "https://user@stud.test" },
		"path":        func(c *Config) { c.FrontendPublicURL = "https://stud.test/path" },
		"port":        func(c *Config) { c.Port = "0" },
		"db":          func(c *Config) { c.DBHost = "host,other" },
		"db port":     func(c *Config) { c.DBPort = "65536" },
		"prefix":      func(c *Config) { c.BasePath = "/api/../" },
		"endpoint":    func(c *Config) { c.S3Endpoint = "http://s3:9000" },
		"shared":      func(c *Config) { c.VideoBucket = c.ImageBucket },
		"name":        func(c *Config) { c.ImageBucket = "../images" },
	} {
		t.Run(label, func(t *testing.T) {
			c := valid()
			bad(&c)
			if c.Validate() == nil {
				t.Fatal("accepted invalid settings")
			}
		})
	}
}
func TestSecret(t *testing.T) {
	f := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(f, []byte(" +@:/?#=x\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_APP_SECRET_FILE", f)
	if v, err := Secret("TEST_APP_SECRET"); err != nil || v != " +@:/?#=x" {
		t.Fatal("secret corrupted")
	}
	t.Setenv("TEST_APP_SECRET", "conflict")
	if _, err := Secret("TEST_APP_SECRET"); err == nil {
		t.Fatal("accepted ambiguous secret")
	}
}
