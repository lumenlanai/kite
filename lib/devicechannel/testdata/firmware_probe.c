// 固件接收探针：把固件 core/wire.c 的 desk_receive 原样链接进来，逐行读 attention_cases.txt，
// 每行一个全新的「已连接、已绑定」设备，打印固件是否接受。仅供 devicechannel 的对照测试用（见 firmware_probe_test.go）。
// 用法：firmware_probe < attention_cases.txt
#include "wire.h"
#include <stdio.h>
#include <string.h>

int main(void) {
    static char line[16384];
    while (fgets(line, sizeof line, stdin)) {
        size_t n = strlen(line);
        while (n && (line[n - 1] == '\n' || line[n - 1] == '\r')) line[--n] = 0;
        if (!n || line[0] == '#') continue;
        char *name = strchr(line, '\t');
        if (!name) continue;
        char *frame = strchr(name + 1, '\t');
        if (!frame) continue;
        *name++ = 0; *frame++ = 0;
        desk d;
        desk_init(&d, NULL, NULL, 42);
        desk_connection(&d, true, 0);
        desk_binding_set(&d, DESK_BOUND, 0);
        printf("%s\t%d\n", name, desk_receive(&d, frame, strlen(frame), 0) ? 1 : 0);
    }
    return 0;
}
