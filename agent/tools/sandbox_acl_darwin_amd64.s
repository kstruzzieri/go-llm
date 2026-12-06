//go:build darwin && amd64

#include "textflag.h"

TEXT libc_fgetattrlist_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_fgetattrlist(SB)
GLOBL	·libc_fgetattrlist_trampoline_addr(SB), RODATA, $8
DATA	·libc_fgetattrlist_trampoline_addr(SB)/8, $libc_fgetattrlist_trampoline<>(SB)

TEXT libc_acl_copy_int_native_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_acl_copy_int_native(SB)
GLOBL	·libc_acl_copy_int_native_trampoline_addr(SB), RODATA, $8
DATA	·libc_acl_copy_int_native_trampoline_addr(SB)/8, $libc_acl_copy_int_native_trampoline<>(SB)

TEXT libc_acl_set_fd_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_acl_set_fd_np(SB)
GLOBL	·libc_acl_set_fd_np_trampoline_addr(SB), RODATA, $8
DATA	·libc_acl_set_fd_np_trampoline_addr(SB)/8, $libc_acl_set_fd_np_trampoline<>(SB)

TEXT libc_acl_free_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_acl_free(SB)
GLOBL	·libc_acl_free_trampoline_addr(SB), RODATA, $8
DATA	·libc_acl_free_trampoline_addr(SB)/8, $libc_acl_free_trampoline<>(SB)

TEXT libc_filesec_init_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_filesec_init(SB)
GLOBL	·libc_filesec_init_trampoline_addr(SB), RODATA, $8
DATA	·libc_filesec_init_trampoline_addr(SB)/8, $libc_filesec_init_trampoline<>(SB)

TEXT libc_filesec_set_property_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_filesec_set_property(SB)
GLOBL	·libc_filesec_set_property_trampoline_addr(SB), RODATA, $8
DATA	·libc_filesec_set_property_trampoline_addr(SB)/8, $libc_filesec_set_property_trampoline<>(SB)

TEXT libc_filesec_free_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_filesec_free(SB)
GLOBL	·libc_filesec_free_trampoline_addr(SB), RODATA, $8
DATA	·libc_filesec_free_trampoline_addr(SB)/8, $libc_filesec_free_trampoline<>(SB)

TEXT libc_fchmodx_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_fchmodx_np(SB)
GLOBL	·libc_fchmodx_np_trampoline_addr(SB), RODATA, $8
DATA	·libc_fchmodx_np_trampoline_addr(SB)/8, $libc_fchmodx_np_trampoline<>(SB)

TEXT libc_mbr_uid_to_uuid_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_mbr_uid_to_uuid(SB)
GLOBL	·libc_mbr_uid_to_uuid_trampoline_addr(SB), RODATA, $8
DATA	·libc_mbr_uid_to_uuid_trampoline_addr(SB)/8, $libc_mbr_uid_to_uuid_trampoline<>(SB)

TEXT libc_mbr_uuid_to_id_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_mbr_uuid_to_id(SB)
GLOBL	·libc_mbr_uuid_to_id_trampoline_addr(SB), RODATA, $8
DATA	·libc_mbr_uuid_to_id_trampoline_addr(SB)/8, $libc_mbr_uuid_to_id_trampoline<>(SB)

TEXT libc_mbr_check_membership_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_mbr_check_membership(SB)
GLOBL	·libc_mbr_check_membership_trampoline_addr(SB), RODATA, $8
DATA	·libc_mbr_check_membership_trampoline_addr(SB)/8, $libc_mbr_check_membership_trampoline<>(SB)
