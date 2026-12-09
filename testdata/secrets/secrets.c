// secrets crashes with fake secrets in its locals, to test redaction. None is real.
#include <stdlib.h>
struct login { const char *user; const char *password; int port; };
struct conn { struct login cred; const char *dsn; };
void use(struct conn *c, const char *api_key) {
	char header[64] = "Authorization: Bearer abc123def456";
	const char *note = "card 4111 1111 1111 1111";
	const char *jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl";
	abort();
}
int main(void) {
	struct conn c = {{"bob", "hunter2", 5432}, "postgres://bob:s3cr3t@db:5432/app"};
	use(&c, "AKIAIOSFODNN7EXAMPLE");
}
