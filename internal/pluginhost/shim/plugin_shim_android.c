#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
 #include <sys/prctl.h>
 #include <sys/socket.h>
 #include <sys/uio.h>
 #include <time.h>
#include <unistd.h>

#define CLIPROXY_ABI_VERSION 1U
#define HEADER_SIZE 24U
#define MAX_METHOD_LEN (64U * 1024U)
#define MAX_PAYLOAD_LEN (128U * 1024U * 1024U)
#define SHUTDOWN_CALL_WAIT_SEC 15

enum {
	MSG_READY = 1,
	MSG_PLUGIN_CALL_REQ = 2,
	MSG_PLUGIN_CALL_RESP = 3,
	MSG_HOST_CALL_REQ = 4,
	MSG_HOST_CALL_RESP = 5,
	MSG_SHUTDOWN_REQ = 6,
	MSG_SHUTDOWN_RESP = 7
};

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

typedef int (*cliproxy_plugin_init_fn)(const cliproxy_host_api*, cliproxy_plugin_api*);

typedef struct pending_host_call {
	uint64_t id;
	int done;
	int32_t rc;
	uint8_t* resp;
	uint32_t resp_len;
	pthread_cond_t cond;
	struct pending_host_call* next;
} pending_host_call;

typedef struct {
	uint64_t id;
	char* method;
	uint8_t* payload;
	uint32_t payload_len;
} plugin_call_task;

static int g_sock_fd = -1;
static cliproxy_plugin_api g_plugin_api;
static pthread_mutex_t g_write_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_mutex_t g_pending_mu = PTHREAD_MUTEX_INITIALIZER;
static pending_host_call* g_pending_head = NULL;
static int g_sock_closed = 0;
static atomic_int g_shutting_down = 0;
static atomic_uint_fast64_t g_next_host_call_id = 1;
static pthread_mutex_t g_calls_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t g_calls_cond = PTHREAD_COND_INITIALIZER;
static int g_active_calls = 0;

static void calls_begin(void) {
	pthread_mutex_lock(&g_calls_mu);
	g_active_calls++;
	pthread_mutex_unlock(&g_calls_mu);
}

static void calls_end(void) {
	pthread_mutex_lock(&g_calls_mu);
	g_active_calls--;
	pthread_cond_broadcast(&g_calls_cond);
	pthread_mutex_unlock(&g_calls_mu);
}

static void calls_wait_idle(void) {
	struct timespec ts;
	clock_gettime(CLOCK_REALTIME, &ts);
	ts.tv_sec += SHUTDOWN_CALL_WAIT_SEC;
	pthread_mutex_lock(&g_calls_mu);
	while (g_active_calls > 0) {
		if (pthread_cond_timedwait(&g_calls_cond, &g_calls_mu, &ts) == ETIMEDOUT) {
			break;
		}
	}
	pthread_mutex_unlock(&g_calls_mu);
}

static void put_u32(uint8_t* b, uint32_t v) {
	b[0] = (uint8_t)(v & 0xffU);
	b[1] = (uint8_t)((v >> 8) & 0xffU);
	b[2] = (uint8_t)((v >> 16) & 0xffU);
	b[3] = (uint8_t)((v >> 24) & 0xffU);
}

static void put_i32(uint8_t* b, int32_t v) {
	put_u32(b, (uint32_t)v);
}

static void put_u64(uint8_t* b, uint64_t v) {
	b[0] = (uint8_t)(v & 0xffU);
	b[1] = (uint8_t)((v >> 8) & 0xffU);
	b[2] = (uint8_t)((v >> 16) & 0xffU);
	b[3] = (uint8_t)((v >> 24) & 0xffU);
	b[4] = (uint8_t)((v >> 32) & 0xffU);
	b[5] = (uint8_t)((v >> 40) & 0xffU);
	b[6] = (uint8_t)((v >> 48) & 0xffU);
	b[7] = (uint8_t)((v >> 56) & 0xffU);
}

static uint32_t get_u32(const uint8_t* b) {
	return ((uint32_t)b[0]) |
	       ((uint32_t)b[1] << 8) |
	       ((uint32_t)b[2] << 16) |
	       ((uint32_t)b[3] << 24);
}

static int32_t get_i32(const uint8_t* b) {
	return (int32_t)get_u32(b);
}

static uint64_t get_u64(const uint8_t* b) {
	return ((uint64_t)b[0]) |
	       ((uint64_t)b[1] << 8) |
	       ((uint64_t)b[2] << 16) |
	       ((uint64_t)b[3] << 24) |
	       ((uint64_t)b[4] << 32) |
	       ((uint64_t)b[5] << 40) |
	       ((uint64_t)b[6] << 48) |
	       ((uint64_t)b[7] << 56);
}

static int read_exact(int fd, uint8_t* buf, size_t n) {
	size_t off = 0;
	while (off < n) {
		ssize_t r = recv(fd, buf + off, n - off, 0);
		if (r < 0) {
			if (errno == EINTR) {
				continue;
			}
			return -1;
		}
		if (r == 0) {
			return -1;
		}
		off += (size_t)r;
	}
	return 0;
}

 static int writev_exact(int fd, struct iovec* iov, int iovcnt) {
 	int idx = 0;
 	while (idx < iovcnt) {
 		if (iov[idx].iov_len == 0) {
 			idx++;
 			continue;
 		}
 		struct msghdr msg;
 		memset(&msg, 0, sizeof(msg));
 		msg.msg_iov = &iov[idx];
 		msg.msg_iovlen = (size_t)(iovcnt - idx);
 		ssize_t w = sendmsg(fd, &msg, MSG_NOSIGNAL);
 		if (w < 0) {
 			if (errno == EINTR) {
 				continue;
 			}
 			return -1;
 		}
 		if (w == 0) {
 			return -1;
 		}
 		size_t rem = (size_t)w;
 		while (idx < iovcnt && rem >= iov[idx].iov_len) {
 			rem -= iov[idx].iov_len;
 			idx++;
 		}
 		if (idx < iovcnt && rem > 0) {
 			iov[idx].iov_base = (uint8_t*)iov[idx].iov_base + rem;
 			iov[idx].iov_len -= rem;
 		}
 	}
 	return 0;
 }

 static int send_frame(
 	uint32_t kind,
 	int32_t rc,
 	uint64_t id,
 	const char* method,
 	uint32_t method_len,
 	const uint8_t* payload,
 	uint32_t payload_len
 ) {
 	uint8_t hdr[HEADER_SIZE];
 	put_u32(hdr + 0, kind);
 	put_i32(hdr + 4, rc);
 	put_u64(hdr + 8, id);
 	put_u32(hdr + 16, method_len);
 	put_u32(hdr + 20, payload_len);

 	struct iovec iov[3];
 	int iovcnt = 0;
 	iov[iovcnt].iov_base = hdr;
 	iov[iovcnt].iov_len = HEADER_SIZE;
 	iovcnt++;
 	if (method_len > 0 && method != NULL) {
 		iov[iovcnt].iov_base = (void*)method;
 		iov[iovcnt].iov_len = method_len;
 		iovcnt++;
 	}
 	if (payload_len > 0 && payload != NULL) {
 		iov[iovcnt].iov_base = (void*)payload;
 		iov[iovcnt].iov_len = payload_len;
 		iovcnt++;
 	}

 	pthread_mutex_lock(&g_write_mu);
 	int res = writev_exact(g_sock_fd, iov, iovcnt);
 	pthread_mutex_unlock(&g_write_mu);
 	return res;
 }

static int shim_host_call(
	void* host_ctx,
	const char* method,
	const uint8_t* request,
	size_t request_len,
	cliproxy_buffer* response
) {
	(void)host_ctx;
	if (response != NULL) {
		response->ptr = NULL;
		response->len = 0;
	}
	if (method == NULL) {
		return 1;
	}
	size_t method_len_sz = strlen(method);
	if (method_len_sz > MAX_METHOD_LEN || request_len > MAX_PAYLOAD_LEN) {
		return 1;
	}

	pending_host_call entry;
	memset(&entry, 0, sizeof(entry));
	entry.id = (uint64_t)atomic_fetch_add_explicit(&g_next_host_call_id, 1, memory_order_relaxed);
	pthread_cond_init(&entry.cond, NULL);

	pthread_mutex_lock(&g_pending_mu);
	if (g_sock_closed) {
		pthread_mutex_unlock(&g_pending_mu);
		pthread_cond_destroy(&entry.cond);
		return 1;
	}
	entry.next = g_pending_head;
	g_pending_head = &entry;
	pthread_mutex_unlock(&g_pending_mu);

	if (send_frame(
		    MSG_HOST_CALL_REQ,
		    0,
		    entry.id,
		    method,
		    (uint32_t)method_len_sz,
		    request,
		    (uint32_t)request_len
	    ) != 0) {
		pthread_mutex_lock(&g_pending_mu);
		pending_host_call** cur = &g_pending_head;
		while (*cur != NULL) {
			if (*cur == &entry) {
				*cur = entry.next;
				break;
			}
			cur = &(*cur)->next;
		}
		pthread_mutex_unlock(&g_pending_mu);
		free(entry.resp);
		pthread_cond_destroy(&entry.cond);
		return 1;
	}

	pthread_mutex_lock(&g_pending_mu);
	while (!entry.done && !g_sock_closed) {
		pthread_cond_wait(&entry.cond, &g_pending_mu);
	}
	int32_t rc = entry.done ? entry.rc : 1;
	uint8_t* resp = entry.resp;
	uint32_t resp_len = entry.resp_len;
	pthread_mutex_unlock(&g_pending_mu);
	pthread_cond_destroy(&entry.cond);

	if (response != NULL && resp != NULL && resp_len > 0) {
		response->ptr = resp;
		response->len = (size_t)resp_len;
	} else {
		free(resp);
	}
	return (int)rc;
}

static void shim_host_free(void* ptr, size_t len) {
	(void)len;
	free(ptr);
}

static void* plugin_call_worker(void* arg) {
	plugin_call_task* task = (plugin_call_task*)arg;
	cliproxy_buffer resp = {NULL, 0};
	int rc = g_plugin_api.call(task->method, task->payload, (size_t)task->payload_len, &resp);

 	if (resp.ptr != NULL && resp.len > MAX_PAYLOAD_LEN) {
 		rc = 1;
 		static const char over_msg[] = "plugin response exceeds maximum frame size";
 		(void)send_frame(MSG_PLUGIN_CALL_RESP, (int32_t)rc, task->id, NULL, 0,
 		                 (const uint8_t*)over_msg, (uint32_t)(sizeof(over_msg) - 1));
 	} else {
 		const uint8_t* out_ptr = NULL;
 		uint32_t out_len = 0;
 		if (resp.ptr != NULL && resp.len > 0) {
 			out_ptr = (const uint8_t*)resp.ptr;
 			out_len = (uint32_t)resp.len;
 		}
 		(void)send_frame(MSG_PLUGIN_CALL_RESP, (int32_t)rc, task->id, NULL, 0, out_ptr, out_len);
 	}
 	if (resp.ptr != NULL && g_plugin_api.free_buffer != NULL) {
 		g_plugin_api.free_buffer(resp.ptr, resp.len);
 	}

 	free(task->method);
 	free(task->payload);
 	free(task);
 	calls_end();
	return NULL;
}

static void* shutdown_worker(void* arg) {
	uint64_t* id_ptr = (uint64_t*)arg;
	uint64_t id = *id_ptr;
	free(id_ptr);

	calls_wait_idle();
	if (g_plugin_api.shutdown != NULL) {
		g_plugin_api.shutdown();
	}
	(void)send_frame(MSG_SHUTDOWN_RESP, 0, id, NULL, 0, NULL, 0);
	shutdown(g_sock_fd, SHUT_RDWR);
	return NULL;
}

static void spawn_detached(void* (*fn)(void*), void* arg) {
	pthread_t tid;
	pthread_attr_t attr;
	pthread_attr_init(&attr);
	pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
	if (pthread_create(&tid, &attr, fn, arg) != 0) {
		pthread_attr_destroy(&attr);
		if (fn == plugin_call_worker) {
			plugin_call_task* task = (plugin_call_task*)arg;
			(void)send_frame(MSG_PLUGIN_CALL_RESP, 1, task->id, NULL, 0, NULL, 0);
			free(task->method);
			free(task->payload);
			free(task);
			calls_end();
		} else if (fn == shutdown_worker) {
			uint64_t* id_ptr = (uint64_t*)arg;
			uint64_t id = *id_ptr;
			free(id_ptr);
			(void)send_frame(MSG_SHUTDOWN_RESP, 1, id, NULL, 0, NULL, 0);
			shutdown(g_sock_fd, SHUT_RDWR);
		}
		return;
	}
	pthread_attr_destroy(&attr);
}

static void* reader_loop(void* arg) {
	(void)arg;
	uint8_t hdr[HEADER_SIZE];
	for (;;) {
		if (read_exact(g_sock_fd, hdr, HEADER_SIZE) != 0) {
			break;
		}
		uint32_t kind = get_u32(hdr + 0);
		int32_t rc = get_i32(hdr + 4);
		uint64_t id = get_u64(hdr + 8);
		uint32_t method_len = get_u32(hdr + 16);
		uint32_t payload_len = get_u32(hdr + 20);

		if (method_len > MAX_METHOD_LEN || payload_len > MAX_PAYLOAD_LEN) {
			break;
		}

		char* method = NULL;
		if (method_len > 0) {
			method = (char*)malloc((size_t)method_len + 1);
			if (method == NULL || read_exact(g_sock_fd, (uint8_t*)method, method_len) != 0) {
				free(method);
				break;
			}
			method[method_len] = '\0';
		}

		uint8_t* payload = NULL;
		if (payload_len > 0) {
			payload = (uint8_t*)malloc(payload_len);
			if (payload == NULL || read_exact(g_sock_fd, payload, payload_len) != 0) {
				free(method);
				free(payload);
				break;
			}
		}

		if (kind == MSG_PLUGIN_CALL_REQ) {
			if (method == NULL) {
				method = strdup("");
			}
			plugin_call_task* task = (plugin_call_task*)malloc(sizeof(plugin_call_task));
			if (task == NULL || method == NULL) {
				free(task);
				free(method);
				free(payload);
				(void)send_frame(MSG_PLUGIN_CALL_RESP, 1, id, NULL, 0, NULL, 0);
				continue;
			}
			task->id = id;
			task->method = method;
			task->payload = payload;
			task->payload_len = payload_len;
			calls_begin();
			spawn_detached(plugin_call_worker, task);
		} else if (kind == MSG_HOST_CALL_RESP) {
			free(method);
			pthread_mutex_lock(&g_pending_mu);
			pending_host_call** cur = &g_pending_head;
			pending_host_call* found = NULL;
			while (*cur != NULL) {
				if ((*cur)->id == id) {
					found = *cur;
					*cur = found->next;
					break;
				}
				cur = &(*cur)->next;
			}
			if (found != NULL) {
				found->rc = rc;
				found->resp = payload;
				found->resp_len = payload_len;
				found->done = 1;
				pthread_cond_signal(&found->cond);
			} else {
				free(payload);
			}
			pthread_mutex_unlock(&g_pending_mu);
		} else if (kind == MSG_SHUTDOWN_REQ) {
			free(method);
			free(payload);
			atomic_store_explicit(&g_shutting_down, 1, memory_order_release);
			uint64_t* id_ptr = (uint64_t*)malloc(sizeof(uint64_t));
			if (id_ptr == NULL) {
				(void)send_frame(MSG_SHUTDOWN_RESP, 1, id, NULL, 0, NULL, 0);
				break;
			}
			*id_ptr = id;
			spawn_detached(shutdown_worker, id_ptr);
		} else {
			free(method);
			free(payload);
		}
	}

	pthread_mutex_lock(&g_pending_mu);
	g_sock_closed = 1;
	pending_host_call* p = g_pending_head;
	g_pending_head = NULL;
	while (p != NULL) {
		pending_host_call* next = p->next;
		p->done = 1;
		p->rc = 1;
		pthread_cond_signal(&p->cond);
		p = next;
	}
	pthread_mutex_unlock(&g_pending_mu);
	return NULL;
}

int main(int argc, char** argv) {
	if (argc < 2) {
		fprintf(stderr, "usage: %s <plugin.so> [sock_fd]\n", argv[0]);
		return 1;
	}
	const char* plugin_path = argv[1];
	g_sock_fd = (argc >= 3) ? atoi(argv[2]) : 3;
	if (g_sock_fd < 0) {
		fprintf(stderr, "invalid socket fd: %d\n", g_sock_fd);
		return 1;
	}
	fcntl(g_sock_fd, F_SETFD, FD_CLOEXEC);

	signal(SIGPIPE, SIG_IGN);
	prctl(PR_SET_PDEATHSIG, SIGTERM);

	pthread_t reader_tid;
	if (pthread_create(&reader_tid, NULL, reader_loop, NULL) != 0) {
		fprintf(stderr, "pthread_create reader_loop failed\n");
		return 1;
	}

	void* handle = dlopen(plugin_path, RTLD_NOW | RTLD_LOCAL);
	if (handle == NULL) {
		const char* err = dlerror();
		fprintf(stderr, "dlopen failed: %s\n", err ? err : "unknown error");
		shutdown(g_sock_fd, SHUT_RDWR);
		pthread_join(reader_tid, NULL);
		return 2;
	}

	dlerror();
	void* init_sym = dlsym(handle, "cliproxy_plugin_init");
	const char* sym_err = dlerror();
	if (init_sym == NULL || sym_err != NULL) {
		fprintf(stderr, "missing cliproxy_plugin_init: %s\n", sym_err ? sym_err : "not found");
		shutdown(g_sock_fd, SHUT_RDWR);
		pthread_join(reader_tid, NULL);
		return 3;
	}

	cliproxy_host_api host_api;
	host_api.abi_version = CLIPROXY_ABI_VERSION;
	host_api.host_ctx = NULL;
	host_api.call = shim_host_call;
	host_api.free_buffer = shim_host_free;

	memset(&g_plugin_api, 0, sizeof(g_plugin_api));
	cliproxy_plugin_init_fn init_fn = (cliproxy_plugin_init_fn)init_sym;
	int rc = init_fn(&host_api, &g_plugin_api);
	if (rc != 0 ||
	    g_plugin_api.abi_version != CLIPROXY_ABI_VERSION ||
	    g_plugin_api.call == NULL ||
	    g_plugin_api.free_buffer == NULL) {
		fprintf(stderr, "cliproxy_plugin_init failed: rc=%d abi=%u\n", rc, g_plugin_api.abi_version);
		if (rc == 0 && g_plugin_api.shutdown != NULL) {
			g_plugin_api.shutdown();
		}
		shutdown(g_sock_fd, SHUT_RDWR);
		pthread_join(reader_tid, NULL);
		return 4;
	}

	if (send_frame(MSG_READY, 0, 0, NULL, 0, NULL, 0) != 0) {
		if (g_plugin_api.shutdown != NULL) {
			g_plugin_api.shutdown();
		}
		shutdown(g_sock_fd, SHUT_RDWR);
		pthread_join(reader_tid, NULL);
		return 5;
	}

	pthread_join(reader_tid, NULL);
	if (!atomic_load_explicit(&g_shutting_down, memory_order_acquire) && g_plugin_api.shutdown != NULL) {
		g_plugin_api.shutdown();
	}
	_exit(0);
}
