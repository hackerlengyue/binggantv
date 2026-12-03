#include <stdint.h>

typedef struct AudioGainAtomic AudioGainAtomic;

AudioGainAtomic *audio_gain_create(uint32_t bits);
void audio_gain_destroy(AudioGainAtomic *gain);
uint32_t audio_gain_load(const AudioGainAtomic *gain);
void audio_gain_store(AudioGainAtomic *gain, uint32_t bits);
