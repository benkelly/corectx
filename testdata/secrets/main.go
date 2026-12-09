// secrets crashes with fake secrets in its locals, to test redaction. None is real.
package main

type Login struct {
	User      string
	Password  string
	Port      int
	SecretKey []byte
	Tokens    []string
}

type Conn struct {
	Cred Login
	DSN  string
}

//go:noinline
func use(c *Conn, apiKey string) {
	header := "Authorization: Bearer abc123def456"
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl"
	var p *int
	_ = header + jwt + apiKey + c.DSN
	*p = 1
}

func main() {
	c := Conn{Login{"bob", "hunter2", 5432, []byte("hunter2"), []string{"abc123def456", "hunter2"}}, "postgres://bob:s3cr3t@db:5432/app"}
	use(&c, "AKIAIOSFODNN7EXAMPLE")
}
