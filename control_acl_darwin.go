package main

/*
#include <errno.h>
#include <sys/acl.h>

static int checkACL(int fd, int repair) {
	acl_t acl = acl_get_fd_np(fd, ACL_TYPE_EXTENDED);
	if (acl == NULL)
		return errno == ENOENT || errno == ENOTSUP ? 0 : errno;
	acl_entry_t entry;
	int has_entry = acl_get_entry(acl, ACL_FIRST_ENTRY, &entry) == 0;
	acl_free(acl);
	if (!has_entry)
		return 0;
	if (!repair)
		return EACCES;
	acl = acl_init(0);
	if (acl == NULL)
		return errno;
	int result = acl_set_fd_np(fd, acl, ACL_TYPE_EXTENDED) == 0 ? 0 : errno;
	acl_free(acl);
	return result == 0 ? checkACL(fd, 0) : result;
}
*/
import "C"

import (
	"fmt"
	"syscall"
)

func checkExtendedACL(fd uintptr, repair bool) error {
	var fix C.int
	if repair {
		fix = 1
	}
	if errno := C.checkACL(C.int(fd), fix); errno != 0 {
		return fmt.Errorf("extended access permissions: %w", syscall.Errno(errno))
	}
	return nil
}
