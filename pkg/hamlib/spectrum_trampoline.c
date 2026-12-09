#include <hamlib/rig.h>
#include <stdint.h>

extern int goSpectrumCallback(uintptr_t handleVal, struct rig_spectrum_line *line);

int hamlibSpectrumTrampoline(RIG *rig, struct rig_spectrum_line *line, rig_ptr_t arg) {
    (void)rig;
    if (arg == NULL || line == NULL) {
        return RIG_OK;
    }
    return goSpectrumCallback(*(uintptr_t *)arg, line);
}

void hamlibRegisterSpectrumCB(RIG *rig, void *arg) {
    if (rig == NULL) {
        return;
    }
    if (arg == NULL) {
        rig_set_spectrum_callback(rig, NULL, NULL);
    } else {
        rig_set_spectrum_callback(rig, hamlibSpectrumTrampoline, arg);
    }
}
