#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <linux/audit.h>
#include <linux/filter.h>
#include <linux/seccomp.h>
#include <stddef.h>
#include <stdio.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <unistd.h>
#define DENY(n) BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, (n), 0, 1), BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO|EPERM)
int main(int argc, char **argv) {
  if (argc < 2) return 125;
  for (int fd=0;fd<3;fd++) {
    int type;
    socklen_t size=sizeof type;
    if (getsockopt(fd,SOL_SOCKET,SO_TYPE,&type,&size)==0) return 125;
  }
  if (syscall(__NR_close_range, 3U, ~0U, 0U)) { perror("close_range"); return 125; }
  struct sock_filter filter[]={
    BPF_STMT(BPF_LD|BPF_W|BPF_ABS,offsetof(struct seccomp_data,arch)),
    BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K,AUDIT_ARCH_X86_64,1,0),
    BPF_STMT(BPF_RET|BPF_K,SECCOMP_RET_KILL_PROCESS),
    BPF_STMT(BPF_LD|BPF_W|BPF_ABS,offsetof(struct seccomp_data,nr)),
    BPF_JUMP(BPF_JMP|BPF_JGE|BPF_K,0x40000000,0,1),
    BPF_STMT(BPF_RET|BPF_K,SECCOMP_RET_KILL_PROCESS),
    DENY(__NR_socket), DENY(__NR_socketpair), DENY(__NR_connect),
    DENY(__NR_io_uring_setup),
    BPF_STMT(BPF_RET|BPF_K,SECCOMP_RET_ALLOW)
  };
  struct sock_fprog p={.len=sizeof(filter)/sizeof(filter[0]),.filter=filter};
  if (prctl(PR_SET_NO_NEW_PRIVS,1,0,0,0) || prctl(PR_SET_SECCOMP,SECCOMP_MODE_FILTER,&p)) {
    perror("seccomp"); return 125;
  }
  execvp(argv[1],argv+1);
  perror("exec"); return 125;
}
