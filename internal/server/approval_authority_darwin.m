//go:build darwin && cgo

#import <Foundation/Foundation.h>
#import <LocalAuthentication/LocalAuthentication.h>
#include "approval_authority.h"

@interface EyrieApprovalAuthentication : NSObject
@property(nonatomic, strong) LAContext *context;
@property(nonatomic) int result;
@end
@implementation EyrieApprovalAuthentication
@end

void *eyrie_approval_auth_begin(const char *reason) {
    @autoreleasepool {
        EyrieApprovalAuthentication *operation = [EyrieApprovalAuthentication new];
        operation.context = [LAContext new];
        // A new context and zero reuse interval require fresh user presence.
        operation.context.touchIDAuthenticationAllowableReuseDuration = 0;
        operation.context.localizedCancelTitle = @"Cancel Eyrie decision";
        if (![operation.context canEvaluatePolicy:LAPolicyDeviceOwnerAuthentication error:NULL]) {
            operation.result = -1;
        } else {
            [operation.context evaluatePolicy:LAPolicyDeviceOwnerAuthentication
                              localizedReason:[NSString stringWithUTF8String:reason]
                                        reply:^(BOOL success, NSError *error) {
                @synchronized(operation) {
                    operation.result = success ? 1 : -1;
                }
            }];
        }
        return (__bridge_retained void *)operation;
    }
}

int eyrie_approval_auth_result(void *handle) {
    EyrieApprovalAuthentication *operation = (__bridge EyrieApprovalAuthentication *)handle;
    @synchronized(operation) {
        return operation.result;
    }
}

void eyrie_approval_auth_end(void *handle) {
    @autoreleasepool {
        EyrieApprovalAuthentication *operation = (__bridge_transfer EyrieApprovalAuthentication *)handle;
        [operation.context invalidate];
    }
}
