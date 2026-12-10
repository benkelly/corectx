// lockcycle: threads that wait for each other's mutexes. A person sends SIGABRT to get a
// core. Modes: "2", two threads take two locks in the opposite order. "3", three threads
// in a cycle, and a fourth that waits for a lock of the cycle. "self", a thread that
// locks its own mutex again.
#include <pthread.h>
#include <string.h>
#include <unistd.h>

static pthread_mutex_t lock_a = PTHREAD_MUTEX_INITIALIZER;
static pthread_mutex_t lock_b = PTHREAD_MUTEX_INITIALIZER;
static pthread_mutex_t lock_c = PTHREAD_MUTEX_INITIALIZER;

struct pair {
	pthread_mutex_t *first, *second;
};

static void *take(void *arg) {
	struct pair *p = arg;
	pthread_mutex_lock(p->first);
	sleep(1);
	pthread_mutex_lock(p->second);
	return NULL;
}

static void *late(void *arg) {
	sleep(2);
	pthread_mutex_lock(arg);
	return NULL;
}

int main(int argc, char **argv) {
	const char *mode = argc > 1 ? argv[1] : "2";
	struct pair ab = {&lock_a, &lock_b}, ba = {&lock_b, &lock_a}, bc = {&lock_b, &lock_c},
		    ca = {&lock_c, &lock_a}, aa = {&lock_a, &lock_a};
	pthread_t t[4];
	int n = 0;
	if (strcmp(mode, "self") == 0) {
		pthread_create(&t[n++], NULL, take, &aa);
	} else if (strcmp(mode, "3") == 0) {
		pthread_create(&t[n++], NULL, take, &ab);
		pthread_create(&t[n++], NULL, take, &bc);
		pthread_create(&t[n++], NULL, take, &ca);
		pthread_create(&t[n++], NULL, late, &lock_a);
	} else {
		pthread_create(&t[n++], NULL, take, &ab);
		pthread_create(&t[n++], NULL, take, &ba);
	}
	for (int i = 0; i < n; i++)
		pthread_join(t[i], NULL);
	return 0;
}
