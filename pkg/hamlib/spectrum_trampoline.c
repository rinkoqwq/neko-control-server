#include <hamlib/rig.h>
#include <stdint.h>

extern int goSpectrumCallback(uintptr_t handleVal, struct rig_spectrum_line *line);

int hamlibSpectrumTrampoline(RIG *rig, struct rig_spectrum_line *line, rig_ptr_t arg) {
    (void)rig;
    if (arg == NULL || line == NULL) {
        return RIG_OK;
    }
    uintptr_t h = *(uintptr_t *)arg;
    return goSpectrumCallback(h, line);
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

int hamlibRigSupportsSpectrum(RIG *rig) {
    if (rig == NULL || rig->caps == NULL) {
        return 0;
    }
    if ((rig->caps->has_set_func & RIG_FUNC_SPECTRUM) != 0) {
        return 1;
    }
    if (rig->caps->spectrum_scopes[0].name != NULL) {
        return 1;
    }
    return 0;
}

int hamlibRigSpectrumScopeCount(RIG *rig) {
    if (rig == NULL || rig->caps == NULL) return 0;
    int n = 0;
    while (n < HAMLIB_MAX_SPECTRUM_SCOPES && rig->caps->spectrum_scopes[n].name != NULL) {
        n++;
    }
    return n;
}

int hamlibRigSpectrumScopeAt(RIG *rig, int idx, int *idOut, const char **nameOut) {
    if (rig == NULL || rig->caps == NULL || idx < 0 || idx >= HAMLIB_MAX_SPECTRUM_SCOPES) return 0;
    if (rig->caps->spectrum_scopes[idx].name == NULL) return 0;
    *idOut = rig->caps->spectrum_scopes[idx].id;
    *nameOut = rig->caps->spectrum_scopes[idx].name;
    return 1;
}

int hamlibRigSpectrumModeCount(RIG *rig) {
    if (rig == NULL || rig->caps == NULL) return 0;
    int n = 0;
    while (n < HAMLIB_MAX_SPECTRUM_MODES && rig->caps->spectrum_modes[n] != RIG_SPECTRUM_MODE_NONE) {
        n++;
    }
    return n;
}

int hamlibRigSpectrumModeAt(RIG *rig, int idx) {
    if (rig == NULL || rig->caps == NULL || idx < 0 || idx >= HAMLIB_MAX_SPECTRUM_MODES) return 0;
    return (int)rig->caps->spectrum_modes[idx];
}

int hamlibRigSpectrumSpanCount(RIG *rig) {
    if (rig == NULL || rig->caps == NULL) return 0;
    int n = 0;
    while (n < HAMLIB_MAX_SPECTRUM_SPANS && rig->caps->spectrum_spans[n] != 0) {
        n++;
    }
    return n;
}

double hamlibRigSpectrumSpanAt(RIG *rig, int idx) {
    if (rig == NULL || rig->caps == NULL || idx < 0 || idx >= HAMLIB_MAX_SPECTRUM_SPANS) return 0;
    return (double)rig->caps->spectrum_spans[idx];
}

int hamlibRigSpectrumAvgCount(RIG *rig) {
    if (rig == NULL || rig->caps == NULL) return 0;
    int n = 0;
    while (n < HAMLIB_MAX_SPECTRUM_AVG_MODES && rig->caps->spectrum_avg_modes[n].name != NULL) {
        n++;
    }
    return n;
}

int hamlibRigSpectrumAvgAt(RIG *rig, int idx, int *idOut, const char **nameOut) {
    if (rig == NULL || rig->caps == NULL || idx < 0 || idx >= HAMLIB_MAX_SPECTRUM_AVG_MODES) return 0;
    if (rig->caps->spectrum_avg_modes[idx].name == NULL) return 0;
    *idOut = rig->caps->spectrum_avg_modes[idx].id;
    *nameOut = rig->caps->spectrum_avg_modes[idx].name;
    return 1;
}
