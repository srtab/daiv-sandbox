/* Reads the TSC on each CPU in turn, pinned, against the kernel's CLOCK_MONOTONIC, and prints each
   CPU's TSC offset from CPU 0 in seconds. A synchronized TSC gives offsets near zero. */
#define _GNU_SOURCE
#include <sched.h>
#include <stdint.h>
#include <stdio.h>
#include <time.h>
#include <unistd.h>
#include <x86intrin.h>

static double mono(void) {
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return ts.tv_sec + ts.tv_nsec / 1e9;
}

static int pin(int cpu) {
	cpu_set_t set;
	CPU_ZERO(&set);
	CPU_SET(cpu, &set);
	return sched_setaffinity(0, sizeof(set), &set);
}

static void sample(double *t, uint64_t *c) {
	double a = mono();
	*c = __rdtsc();
	*t = (a + mono()) / 2;
}

int main(void) {
	int n = sysconf(_SC_NPROCESSORS_ONLN);
	double t0, t1, t;
	uint64_t c0, c1, c;
	pin(0);
	sample(&t0, &c0);
	usleep(500000);
	sample(&t1, &c1);
	double hz = (c1 - c0) / (t1 - t0);
	printf("cpu0 tsc rate %.0f Hz\n", hz);
	for (int round = 0; round < 3; round++) {
		for (int cpu = 0; cpu < n; cpu++) {
			if (pin(cpu) != 0) {
				printf("cpu%d: cannot pin\n", cpu);
				continue;
			}
			sample(&t, &c);
			double expected = c0 + (t - t0) * hz;
			printf("round %d cpu%-2d offset %+.6f s\n", round, cpu, ((double)c - expected) / hz);
		}
	}
	return 0;
}
