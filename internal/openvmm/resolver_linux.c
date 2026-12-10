#include <resolv.h>

#if defined(__GLIBC__) && (__GLIBC__ * 100 + __GLIBC_MINOR__ < 234)
// OpenVMM uses the public name introduced in glibc 2.34; older libraries export __res_nsend.
#undef res_nsend

extern int __res_nsend(res_state state, const unsigned char *message, int message_length, unsigned char *answer, int answer_length);

int res_nsend(res_state state, const unsigned char *message, int message_length, unsigned char *answer, int answer_length) {
	return __res_nsend(state, message, message_length, answer, answer_length);
}
#endif
