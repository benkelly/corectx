// Use-after-free across two threads: canceller frees the book while main applies a fill.
#include <pthread.h>
#include <stdlib.h>
#include <unistd.h>

struct book { int qty; };
struct fill { struct book *book; int qty; };

static pthread_mutex_t book_lock = PTHREAD_MUTEX_INITIALIZER;
static struct fill the_fill;

static void *idle_worker(void *arg) {
	for (;;) pause();
}

static void *lock_waiter(void *arg) {
	pthread_mutex_lock(&book_lock);
	pthread_mutex_unlock(&book_lock);
	return NULL;
}

static void cancel_all(void) {
	free(the_fill.book);
	the_fill.book = NULL;
}

static void *canceller(void *arg) {
	pthread_mutex_lock(&book_lock);
	cancel_all();
	for (;;) pause();
}

static void apply_fill(struct fill *f) {
	f->book->qty -= f->qty;
}

int main(void) {
	pthread_t t;
	the_fill.book = calloc(1, sizeof *the_fill.book);
	the_fill.qty = 1;
	for (int i = 0; i < 4; i++) pthread_create(&t, NULL, idle_worker, NULL);
	pthread_create(&t, NULL, canceller, NULL);
	sleep(1);
	for (int i = 0; i < 2; i++) pthread_create(&t, NULL, lock_waiter, NULL);
	sleep(1);
	apply_fill(&the_fill);
	return 0;
}
