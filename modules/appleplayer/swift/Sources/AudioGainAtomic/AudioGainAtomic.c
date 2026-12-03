#include "AudioGainAtomic.h"
#include <stdatomic.h>
#include <stdlib.h>

_Static_assert(ATOMIC_INT_LOCK_FREE == 2, "Audio gain must be lock-free.");

struct AudioGainAtomic {
    _Atomic uint32_t bits;
};

AudioGainAtomic *audio_gain_create(uint32_t bits) {
    AudioGainAtomic *gain = malloc(sizeof(*gain));
    if (gain) {
        atomic_init(&gain->bits, bits);
    }
    return gain;
}

void audio_gain_destroy(AudioGainAtomic *gain) {
    free(gain);
}

uint32_t audio_gain_load(const AudioGainAtomic *gain) {
    return atomic_load_explicit(&gain->bits, memory_order_relaxed);
}

void audio_gain_store(AudioGainAtomic *gain, uint32_t bits) {
    atomic_store_explicit(&gain->bits, bits, memory_order_relaxed);
}
