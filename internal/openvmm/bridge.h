#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <stdbool.h>

typedef struct Handle OpenVMM;

OpenVMM *contain_openvmm_new(void);
void contain_fuse_serve(uintptr_t socket, const char *path, bool readonly);
void contain_openvmm_stop(OpenVMM *handle);
void contain_openvmm_free(OpenVMM *handle);
int32_t contain_openvmm_run(OpenVMM *handle, size_t argc, char **argv,
                            uintptr_t log);
