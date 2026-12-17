// Package config owns startup settings. Secret values are only read from files.
package config

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type Config struct {
	Port, BasePath, FrontendPublicURL          string
	ServerName, CAFile                         string
	Certificate                                tls.Certificate
	Roots                                      *x509.CertPool
	DBHost, DBPort, DBName, DBUser, DBPassword string
	S3Endpoint, S3AccessKey, S3SecretKey       string
	ImageBucket, VideoBucket, DocumentBucket   string
}

func Secret(key string) (string, error) {
	if _, set := os.LookupEnv(key); set {
		return "", fmt.Errorf("use %s_FILE only", key)
	}
	b, err := os.ReadFile(os.Getenv(key + "_FILE"))
	if err != nil {
		return "", fmt.Errorf("cannot read %s_FILE", key)
	}
	v := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if strings.TrimSpace(v) == "" || strings.ContainsAny(v, "\r\n\x00") {
		return "", fmt.Errorf("invalid %s_FILE", key)
	}
	return v, nil
}

var label = regexp.MustCompile("^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$")
var bucket = regexp.MustCompile("^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$")
var path = regexp.MustCompile("^(/[-a-zA-Z0-9_]+)*/$")

func hostOK(s string) bool {
	if len(s) > 253 {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if !label.MatchString(part) {
			return false
		}
	}
	return true
}
func portOK(s string) bool {
	n, e := strconv.ParseUint(s, 10, 16)
	return e == nil && n > 0
}

func (c Config) Validate() error {
	u, err := url.Parse(c.FrontendPublicURL)
	if err != nil || u.Scheme != "https" || !hostOK(u.Hostname()) || u.User != nil ||
		c.FrontendPublicURL != "https://"+u.Host || strings.HasSuffix(u.Host, ":") ||
		(u.Port() != "" && !portOK(u.Port())) {
		return errors.New("FRONTEND_PUBLIC_URL must be an HTTPS origin without a trailing slash")
	}
	if !path.MatchString(c.BasePath) {
		return errors.New("BASE_PATH must start and end with /")
	}
	if !hostOK(c.ServerName) || !portOK(c.Port) {
		return errors.New("invalid backend TLS name or port")
	}
	if !hostOK(c.DBHost) || !portOK(c.DBPort) || c.DBName == "" || c.DBUser == "" || strings.ContainsAny(c.DBName, "/\\?#") {
		return errors.New("invalid DB settings")
	}
	host, port, e := net.SplitHostPort(c.S3Endpoint)
	if e != nil || !hostOK(host) || !portOK(port) {
		return errors.New("S3_ENDPOINT must be host:port")
	}
	seen := map[string]bool{}
	for _, name := range []string{c.ImageBucket, c.VideoBucket, c.DocumentBucket} {
		if !bucket.MatchString(name) || seen[name] {
			return errors.New("require three distinct valid bucket names")
		}
		seen[name] = true
	}
	return nil
}

func Load() (Config, error) {
	get := os.Getenv
	c := Config{
		Port: get("PORT"), BasePath: get("BASE_PATH"), FrontendPublicURL: get("FRONTEND_PUBLIC_URL"),
		ServerName: get("BACKEND_TLS_SERVER_NAME"), CAFile: get("CA_BUNDLE_FILE"),
		DBHost: get("DB_HOST"), DBPort: get("DB_PORT"), DBName: get("DB_NAME"), DBUser: get("DB_APP_USER"),
		S3Endpoint: get("S3_ENDPOINT"), ImageBucket: get("IMAGE_BUCKET"), VideoBucket: get("VIDEO_BUCKET"), DocumentBucket: get("DOCUMENT_BUCKET"),
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	for key, dst := range map[string]*string{"DB_PASSWORD": &c.DBPassword, "S3_ACCESS_KEY": &c.S3AccessKey, "S3_SECRET_KEY": &c.S3SecretKey} {
		value, err := Secret(key)
		if err != nil {
			return Config{}, err
		}
		*dst = value
	}
	pem, err := os.ReadFile(c.CAFile)
	c.Roots = x509.NewCertPool()
	if err != nil || !c.Roots.AppendCertsFromPEM(pem) {
		return Config{}, errors.New("invalid CA_BUNDLE_FILE")
	}
	cert, err := tls.LoadX509KeyPair(get("TLS_CERT_FILE"), get("TLS_KEY_FILE"))
	if err != nil {
		return Config{}, errors.New("invalid TLS certificate or key")
	}
	chain := x509.NewCertPool()
	for _, der := range cert.Certificate[1:] {
		middle, err := x509.ParseCertificate(der)
		if err != nil {
			return Config{}, errors.New("invalid intermediate certificate")
		}
		chain.AddCert(middle)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return Config{}, errors.New("invalid leaf certificate")
	}
	if _, err = leaf.Verify(x509.VerifyOptions{Roots: c.Roots, Intermediates: chain, DNSName: c.ServerName}); err != nil {
		return Config{}, errors.New("backend TLS certificate verification failed (CA, validity or SAN)")
	}
	cert.Leaf = leaf
	c.Certificate = cert
	return c, nil
}
