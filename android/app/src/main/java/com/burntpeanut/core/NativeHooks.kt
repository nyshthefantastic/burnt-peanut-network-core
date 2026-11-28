package com.burntpeanut.core

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Log
import java.io.File
import java.security.InvalidKeyException
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.Signature
import java.util.concurrent.ConcurrentHashMap

object NativeHooks {
    private const val TAG = "NativeHooks"
    private const val ANDROID_KEYSTORE = "AndroidKeyStore"
    private const val SIGNING_ALIAS = "burnt_peanut_mvp_ed25519"
    private const val ML_OK = 0
    private const val ML_ERR_INTERNAL = 7

    interface TransferEventsListener {
        fun onChunkReceived(fileHashHex: String, chunkIndex: Int, byteCount: Int)
        fun onProgress(peerId: Long, percent: Int)
        fun onComplete(peerId: Long, fileHashHex: String)
        fun onFailed(peerId: Long, errorCode: Int)
    }

    @Volatile
    private var transferListener: TransferEventsListener? = null

    fun setTransferEventsListener(listener: TransferEventsListener?) {
        transferListener = listener
    }

    private val chunkStore = ConcurrentHashMap<String, ByteArray>()
    @Volatile
    private var cachedKeyPair: KeyPair? = null

    @JvmStatic
    fun onSend(peerId: Long, data: ByteArray): Int {
        Log.d(TAG, "send peer=$peerId bytes=${data.size}")
        val ok = BleTransportManager.send(peerId, data)
        return if (ok) ML_OK else ML_ERR_INTERNAL
    }

    @JvmStatic
    fun onStartAdvertising(payload: ByteArray): Int {
        Log.d(TAG, "startAdvertising bytes=${payload.size}")
        return ML_OK
    }

    @JvmStatic
    fun onStopAdvertising(): Int = ML_OK
    @JvmStatic
    fun onStartScanning(): Int = ML_OK
    @JvmStatic
    fun onStopScanning(): Int = ML_OK
    @JvmStatic
    fun onDisconnect(peerId: Long): Int {
        Log.d(TAG, "disconnect peer=$peerId")
        return ML_OK
    }

    // Temporary software signing seam; Keystore migration can replace this body later.
    @JvmStatic
    fun onSignSecure(data: ByteArray): ByteArray? {
        return runCatching {
            signWithCurrentKey(data)
        }.recoverCatching {
            // Self-heal corrupted/incompatible keystore alias by rotating once.
            if (it is InvalidKeyException) {
                Log.w(TAG, "sign key invalid; rotating alias: ${it.message}")
                rotateSigningKey()
                signWithCurrentKey(data)
            } else {
                throw it
            }
        }.onFailure {
            Log.e(TAG, "onSignSecure failed: ${it.message}", it)
        }.getOrNull()
    }

    @JvmStatic
    // The core expects the raw 32-byte Ed25519 key; Java encodes it as X.509
    // SubjectPublicKeyInfo (12-byte prefix + 32 key bytes).
    fun onGetPublicKey(): ByteArray = runCatching {
        val encoded = getSigningKeyPair().public.encoded
        if (encoded.size == 44) encoded.copyOfRange(12, 44) else encoded
    }
        .onFailure { Log.e(TAG, "onGetPublicKey failed: ${it.message}", it) }
        .getOrElse { ByteArray(0) }
    @JvmStatic
    fun onGetAttestation(): ByteArray = ByteArray(0)
    @JvmStatic
    fun onHasSecureElement(): Boolean = false

    private fun chunkKey(fileHash: ByteArray, chunkIndex: Int): String {
        val hashHex = fileHash.joinToString("") { "%02x".format(it) }
        return "$hashHex:$chunkIndex"
    }

    @JvmStatic
    fun onWriteChunk(fileHash: ByteArray, chunkIndex: Int, data: ByteArray): Int {
        val key = chunkKey(fileHash, chunkIndex)
        return runCatching {
            chunkStore[key] = data
            val persisted = persistChunk(fileHash, chunkIndex, data)
            Log.d(TAG, "writeChunk ok key=$key bytes=${data.size} persisted=$persisted")
            val hashHex = fileHash.joinToString("") { "%02x".format(it) }
            transferListener?.onChunkReceived(hashHex, chunkIndex, data.size)
            ML_OK
        }.getOrElse {
            Log.e(TAG, "writeChunk failed key=$key bytes=${data.size}: ${it.message}", it)
            ML_ERR_INTERNAL
        }
    }

    @JvmStatic
    fun onReadChunk(fileHash: ByteArray, chunkIndex: Int): ByteArray? {
        return chunkStore[chunkKey(fileHash, chunkIndex)] ?: readPersistedChunk(fileHash, chunkIndex)
    }

    @JvmStatic
    fun onHasChunk(fileHash: ByteArray, chunkIndex: Int): Boolean {
        if (chunkStore.containsKey(chunkKey(fileHash, chunkIndex))) return true
        val f = chunkPath(fileHash, chunkIndex)
        return f.exists()
    }

    @JvmStatic
    fun onDeleteFile(fileHash: ByteArray): Int {
        val prefix = fileHash.joinToString("") { "%02x".format(it) } + ":"
        chunkStore.keys.removeIf { it.startsWith(prefix) }
        val dir = File(CoreBridge.appFilesDir, "chunks")
        if (dir.exists()) dir.listFiles()?.forEach { if (it.name.startsWith(prefix)) it.delete() }
        return ML_OK
    }

    @JvmStatic
    fun onAvailableSpace(): Long = File(CoreBridge.appFilesDir).usableSpace

    @JvmStatic
    fun onNotifyTransferProgress(peerId: Long, percent: Int) {
        Log.i(TAG, "progress peer=$peerId percent=$percent")
        transferListener?.onProgress(peerId, percent)
    }

    @JvmStatic
    fun onNotifyTransferComplete(peerId: Long, fileHash: ByteArray) {
        val hashHex = fileHash.joinToString("") { "%02x".format(it) }
        Log.i(TAG, "complete peer=$peerId fileHash=$hashHex")
        transferListener?.onComplete(peerId, hashHex)
    }

    @JvmStatic
    fun onNotifyTransferFailed(peerId: Long, errorCode: Int) {
        Log.w(TAG, "failed peer=$peerId error=$errorCode")
        transferListener?.onFailed(peerId, errorCode)
    }

    @JvmStatic
    fun onNotifyPeerVerified(peerId: Long, valid: Boolean) {
        Log.i(TAG, "peerVerified peer=$peerId valid=$valid")
    }

    @JvmStatic
    fun onNotifyForkDetected(devicePubkey: ByteArray) {
        Log.w(TAG, "forkDetected pubkey=${devicePubkey.size}B")
    }

    @JvmStatic
    fun onNotifyBalanceChanged(newBalance: Long) {
        Log.i(TAG, "balanceChanged value=$newBalance")
    }

    @JvmStatic
    fun onNotifyGossipReceived(peerId: Long) {
        Log.i(TAG, "gossipReceived peer=$peerId")
    }

    @JvmStatic
    fun onBridgeError(message: String) {
        Log.e(TAG, message)
    }

    private fun chunkDir(): File {
        val dir = File(CoreBridge.appFilesDir, "chunks")
        if (!dir.exists()) dir.mkdirs()
        return dir
    }

    private fun chunkPath(fileHash: ByteArray, chunkIndex: Int): File {
        val hashHex = fileHash.joinToString("") { "%02x".format(it) }
        return File(chunkDir(), "${hashHex}:${chunkIndex}.bin")
    }

    private fun persistChunk(fileHash: ByteArray, chunkIndex: Int, data: ByteArray): Boolean {
        return runCatching {
            chunkPath(fileHash, chunkIndex).writeBytes(data)
            true
        }.getOrElse {
            onBridgeError("persistChunk failed: ${it.message}")
            false
        }
    }

    private fun readPersistedChunk(fileHash: ByteArray, chunkIndex: Int): ByteArray? {
        val f = chunkPath(fileHash, chunkIndex)
        if (!f.exists()) return null
        return runCatching { f.readBytes() }.getOrNull()
    }

    private fun loadOrCreateSigningKeyPair(): KeyPair {
        val keyStore = KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }
        val existing = keyStore.getEntry(SIGNING_ALIAS, null) as? KeyStore.PrivateKeyEntry
        if (existing != null) {
            return KeyPair(existing.certificate.publicKey, existing.privateKey)
        }

        val generator = KeyPairGenerator.getInstance("Ed25519", ANDROID_KEYSTORE)
        val spec = KeyGenParameterSpec.Builder(
            SIGNING_ALIAS,
            KeyProperties.PURPOSE_SIGN or KeyProperties.PURPOSE_VERIFY,
        )
            .setDigests(KeyProperties.DIGEST_NONE)
            .build()
        generator.initialize(spec)
        return generator.generateKeyPair()
    }

    @Synchronized
    private fun getSigningKeyPair(): KeyPair {
        val existing = cachedKeyPair
        if (existing != null) return existing
        val created = loadOrCreateSigningKeyPair()
        cachedKeyPair = created
        return created
    }

    private fun signWithCurrentKey(data: ByteArray): ByteArray {
        // Do not force AndroidKeyStore provider for Signature lookup:
        // some devices expose keystore-backed Ed25519 keys but route signing
        // through a different provider implementation.
        val signer = Signature.getInstance("Ed25519")
        signer.initSign(getSigningKeyPair().private)
        signer.update(data)
        return signer.sign()
    }

    @Synchronized
    private fun rotateSigningKey() {
        val keyStore = KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }
        runCatching { keyStore.deleteEntry(SIGNING_ALIAS) }
        cachedKeyPair = loadOrCreateSigningKeyPair()
    }
}
