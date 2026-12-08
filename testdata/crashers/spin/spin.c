// spin keeps one CPU busy in hot_inner, so that a live inspection has a stack to find.
static volatile unsigned long sink;

__attribute__((noinline)) static void hot_inner(void) {
	for (int i = 0; i < 1000; i++)
		sink += i;
}

__attribute__((noinline)) static void hot_loop(void) {
	for (;;)
		hot_inner();
}

int main(void) {
	hot_loop();
}
