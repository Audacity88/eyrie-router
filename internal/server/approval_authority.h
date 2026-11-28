#ifndef EYRIE_APPROVAL_AUTHORITY_H
#define EYRIE_APPROVAL_AUTHORITY_H
void *eyrie_approval_auth_begin(const char *reason);
int eyrie_approval_auth_result(void *operation);
void eyrie_approval_auth_end(void *operation);
#endif
