#define _GNU_SOURCE
#include <dlfcn.h>
#include <pthread.h>
#include <stdarg.h>
#include <stddef.h>
#include <stdio.h>

typedef struct evp_kdf_ctx_st EVP_KDF_CTX;

static pthread_once_t load_once = PTHREAD_ONCE_INIT;
static EVP_KDF_CTX *(*ctx_new_id)(int);
static void (*ctx_free)(EVP_KDF_CTX *);
static void (*reset)(EVP_KDF_CTX *);
static int (*vctrl)(EVP_KDF_CTX *, int, va_list);
static int (*ctrl_str)(EVP_KDF_CTX *, const char *, const char *);
static size_t (*size)(EVP_KDF_CTX *);
static int (*derive)(EVP_KDF_CTX *, unsigned char *, size_t);
static int available;

static void load_system_kdf(void)
{
    static const char *const paths[] = {
#ifdef SYSTEM_LIBCRYPTO
        SYSTEM_LIBCRYPTO,
#endif
        "/lib64/libcrypto.so.1.1",
        "/usr/lib64/libcrypto.so.1.1",
        "/usr/lib/aarch64-linux-gnu/libcrypto.so.1.1",
        "/usr/lib/x86_64-linux-gnu/libcrypto.so.1.1",
        "/usr/lib/loongarch64-linux-gnu/libcrypto.so.1.1",
        "/lib/aarch64-linux-gnu/libcrypto.so.1.1",
        "/lib/x86_64-linux-gnu/libcrypto.so.1.1"
    };
    int flags = RTLD_LAZY | RTLD_LOCAL;
#ifdef RTLD_DEEPBIND
    /* 系统 OpenSSL 内部也应优先绑定到自身，避免混用两套实现。 */
    flags |= RTLD_DEEPBIND;
#endif
    for (size_t i = 0; i < sizeof(paths) / sizeof(paths[0]); i++) {
        void *crypto = dlopen(paths[i], flags);
        if (crypto == NULL)
            continue;
        ctx_new_id = dlsym(crypto, "EVP_KDF_CTX_new_id");
        ctx_free = dlsym(crypto, "EVP_KDF_CTX_free");
        reset = dlsym(crypto, "EVP_KDF_reset");
        vctrl = dlsym(crypto, "EVP_KDF_vctrl");
        ctrl_str = dlsym(crypto, "EVP_KDF_ctrl_str");
        size = dlsym(crypto, "EVP_KDF_size");
        derive = dlsym(crypto, "EVP_KDF_derive");
        available = ctx_new_id && ctx_free && reset && vctrl && ctrl_str && size && derive;
        if (available)
            return;
        dlclose(crypto);
    }
    fprintf(stderr, "cndbgo: system OpenSSL 1.1 EVP_KDF interface unavailable\n");
}

static int system_kdf_ready(void)
{
    pthread_once(&load_once, load_system_kdf);
    return available;
}

EVP_KDF_CTX *EVP_KDF_CTX_new_id(int id)
{
    return system_kdf_ready() ? ctx_new_id(id) : NULL;
}

void EVP_KDF_CTX_free(EVP_KDF_CTX *ctx)
{
    if (system_kdf_ready())
        ctx_free(ctx);
}

void EVP_KDF_reset(EVP_KDF_CTX *ctx)
{
    if (system_kdf_ready())
        reset(ctx);
}

int EVP_KDF_vctrl(EVP_KDF_CTX *ctx, int cmd, va_list args)
{
    return system_kdf_ready() ? vctrl(ctx, cmd, args) : 0;
}

int EVP_KDF_ctrl(EVP_KDF_CTX *ctx, int cmd, ...)
{
    va_list args;
    va_start(args, cmd);
    int result = system_kdf_ready() ? vctrl(ctx, cmd, args) : 0;
    va_end(args);
    return result;
}

int EVP_KDF_ctrl_str(EVP_KDF_CTX *ctx, const char *type, const char *value)
{
    return system_kdf_ready() ? ctrl_str(ctx, type, value) : 0;
}

size_t EVP_KDF_size(EVP_KDF_CTX *ctx)
{
    return system_kdf_ready() ? size(ctx) : 0;
}

int EVP_KDF_derive(EVP_KDF_CTX *ctx, unsigned char *key, size_t keylen)
{
    return system_kdf_ready() ? derive(ctx, key, keylen) : 0;
}
